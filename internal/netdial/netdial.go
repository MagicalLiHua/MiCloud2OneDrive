package netdial

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/huali/m2od/internal/config"
)

// Options configures direct-connection optimization while strictly preserving
// TLS SNI and full certificate verification. Never disables verification.
type Options struct {
	DoHURL       string
	CandidateIPs map[string][]string
	ProxyURL     string
	ProbeTimeout time.Duration
	CacheTTL     time.Duration
	ChunkBytes   int64
}

type cachedEndpoint struct {
	ip      netip.Addr
	expires time.Time
}

type Dialer struct {
	opts        Options
	dohClient   *http.Client
	dialContext func(context.Context, string, string) (net.Conn, error)
	now         func() time.Time

	mu    sync.Mutex
	cache map[string]cachedEndpoint
	rr    map[string]*atomic.Uint64
}

func New(opts Options) (*Dialer, error) {
	if opts.ChunkBytes == 0 {
		opts.ChunkBytes = config.DefaultChunkBytes
	}
	if err := ValidateChunkSize(opts.ChunkBytes); err != nil {
		return nil, err
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = 2500 * time.Millisecond
	}
	if opts.CacheTTL <= 0 {
		opts.CacheTTL = 10 * time.Minute
	}
	if opts.DoHURL != "" {
		u, err := url.Parse(opts.DoHURL)
		if err != nil || (u.Scheme != "https" && !isLoopbackHTTP(u)) || u.User != nil {
			return nil, errors.New("invalid dohUrl")
		}
	}
	if opts.ProxyURL != "" {
		if _, err := url.Parse(opts.ProxyURL); err != nil {
			return nil, errors.New("invalid proxyUrl")
		}
	}
	for host, list := range opts.CandidateIPs {
		if host == "" {
			return nil, errors.New("empty candidate host")
		}
		for _, raw := range list {
			ip, err := netip.ParseAddr(raw)
			if err != nil || !isAllowedResolvedIP(ip) {
				return nil, fmt.Errorf("disallowed candidate IP for %s", host)
			}
		}
	}
	return &Dialer{
		opts:        opts,
		dohClient:   &http.Client{Timeout: opts.ProbeTimeout},
		dialContext: (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		now:         time.Now,
		cache:       make(map[string]cachedEndpoint),
		rr:          make(map[string]*atomic.Uint64),
	}, nil
}

func ValidateChunkSize(n int64) error {
	if n <= 0 || n > config.MaxChunkBytes || n%config.ChunkAlignment != 0 {
		return errors.New("chunk size must be a multiple of 320 KiB in (0, 10 MiB]")
	}
	return nil
}

// RecommendedChunkBytes returns a 320 KiB-aligned chunk size tuned to observed TLS RTT.
func RecommendedChunkBytes(tlsMs int64) int64 {
	switch {
	case tlsMs <= 0:
		return config.DefaultChunkBytes
	case tlsMs >= 800:
		return 1280 << 10 // 1.25 MiB (4 x 320 KiB) for high-latency/lossy paths
	case tlsMs >= 350:
		return 2560 << 10 // 2.5 MiB (8 x 320 KiB)
	case tlsMs <= 120:
		return 10 << 20 // 10 MiB (32 x 320 KiB) on fast links
	default:
		return config.DefaultChunkBytes // 5 MiB (16 x 320 KiB)
	}
}

func clientTLSConfig(host string) *tls.Config {
	return &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
	}
}

func clientTLSConfigH1(host string) *tls.Config {
	return &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
}

func (d *Dialer) Transport() *http.Transport {
	return d.newTransport(true)
}

// TransportH1 returns a multi-TCP HTTP/1.1 transport sharing the exact same
// candidate-IP optimizer, strict TLS verification, and proxy settings. Used
// for parallel Range downloads so workers use independent TCP flows instead of
// multiplexing over one congested HTTP/2 connection.
func (d *Dialer) TransportH1() *http.Transport {
	return d.newTransport(false)
}

func (d *Dialer) newTransport(http2 bool) *http.Transport {
	tlsCfg := clientTLSConfig("")
	if !http2 {
		tlsCfg = clientTLSConfigH1("")
	}
	tr := &http.Transport{
		ForceAttemptHTTP2:     http2,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig:       tlsCfg,
	}
	if d.opts.ProxyURL != "" {
		if pu, err := url.Parse(d.opts.ProxyURL); err == nil {
			tr.Proxy = http.ProxyURL(pu)
			tr.DialContext = d.dialContext
			return tr
		}
	}
	if http2 {
		tr.DialTLSContext = d.DialTLSContext
	} else {
		tr.DialTLSContext = d.dialTLSContextH1
	}
	return tr
}

func (d *Dialer) dialTLSContextH1(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	candidates := d.candidateIPsForHost(host)
	if len(candidates) == 0 {
		return d.dialTLSWithConfig(ctx, network, addr, clientTLSConfigH1)
	}
	tlsCfg := clientTLSConfigH1(host)
	start := d.nextRRIndex(host, len(candidates))
	seen := make(map[netip.Addr]struct{}, len(candidates))
	for offset := range len(candidates) {
		ip := candidates[(start+offset)%len(candidates)]
		seen[ip] = struct{}{}
		conn, derr := d.dialVerifiedTLS(ctx, network, net.JoinHostPort(ip.String(), port), tlsCfg)
		if derr == nil {
			return conn, nil
		}
	}
	// All configured candidates failed; try fresh DoH IPs (if configured), then system DNS.
	if d.opts.DoHURL != "" {
		if ips, rerr := d.ResolveDoH(ctx, host); rerr == nil {
			var fresh []netip.Addr
			for _, ip := range ips {
				if _, dup := seen[ip]; !dup && isAllowedResolvedIP(ip) {
					seen[ip] = struct{}{}
					fresh = append(fresh, ip)
				}
			}
			if len(fresh) > 0 {
				if ip, err := d.raceIPsWithConfig(ctx, host, port, fresh, clientTLSConfigH1); err == nil {
					if conn, derr := d.dialVerifiedTLS(ctx, network, net.JoinHostPort(ip.String(), port), tlsCfg); derr == nil {
						return conn, nil
					}
				}
			}
		}
	}
	return d.dialVerifiedTLS(ctx, network, addr, tlsCfg)
}

func (d *Dialer) candidateIPsForHost(host string) []netip.Addr {
	rawList := d.opts.CandidateIPs[host]
	if len(rawList) == 0 {
		return nil
	}
	out := make([]netip.Addr, 0, len(rawList))
	seen := make(map[netip.Addr]struct{}, len(rawList))
	for _, raw := range rawList {
		ip, err := netip.ParseAddr(raw)
		if err != nil || !isAllowedResolvedIP(ip) {
			continue
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		out = append(out, ip)
	}
	return out
}

func (d *Dialer) nextRRIndex(host string, n int) int {
	d.mu.Lock()
	if d.rr == nil {
		d.rr = make(map[string]*atomic.Uint64)
	}
	ctr := d.rr[host]
	if ctr == nil {
		ctr = &atomic.Uint64{}
		d.rr[host] = ctr
	}
	d.mu.Unlock()
	return int((ctr.Add(1) - 1) % uint64(n))
}

// DialTLSContext tries a cached or probed candidate/DoH IP while strictly
// enforcing the original host's SNI and certificate verification, falling back
// cleanly to system DNS if optimization fails.
func (d *Dialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.dialTLSWithConfig(ctx, network, addr, clientTLSConfig)
}

func (d *Dialer) dialTLSWithConfig(ctx context.Context, network, addr string, makeTLS func(string) *tls.Config) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	tlsCfg := makeTLS(host)
	if ip, ok := d.getCached(host); ok {
		conn, err := d.dialVerifiedTLS(ctx, network, net.JoinHostPort(ip.String(), port), tlsCfg)
		if err == nil {
			return conn, nil
		}
		d.evict(host)
	}
	if ip, err := d.pickBestIP(ctx, host, port); err == nil {
		conn, derr := d.dialVerifiedTLS(ctx, network, net.JoinHostPort(ip.String(), port), tlsCfg)
		if derr == nil {
			d.putCached(host, ip)
			return conn, nil
		}
	}
	return d.dialVerifiedTLS(ctx, network, addr, tlsCfg)
}

func (d *Dialer) dialVerifiedTLS(ctx context.Context, network, target string, tlsCfg *tls.Config) (net.Conn, error) {
	raw, err := d.dialContext(ctx, network, target)
	if err != nil {
		return nil, err
	}
	tlsConn := tls.Client(raw, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return tlsConn, nil
}

func (d *Dialer) pickBestIP(ctx context.Context, host, port string) (netip.Addr, error) {
	// Prefer already-optimized candidate IPs immediately without blocking on a
	// synchronous DoH lookup on every cold TLS dial.
	var candidates []netip.Addr
	seen := map[netip.Addr]struct{}{}
	add := func(ip netip.Addr) {
		if _, ok := seen[ip]; !ok && isAllowedResolvedIP(ip) {
			seen[ip] = struct{}{}
			candidates = append(candidates, ip)
		}
	}
	for _, raw := range d.opts.CandidateIPs[host] {
		if ip, err := netip.ParseAddr(raw); err == nil {
			add(ip)
		}
	}
	if len(candidates) > 0 {
		if ip, err := d.raceIPs(ctx, host, port, candidates); err == nil {
			return ip, nil
		}
	}
	if d.opts.DoHURL != "" {
		if ips, err := d.ResolveDoH(ctx, host); err == nil {
			var fresh []netip.Addr
			for _, ip := range ips {
				if _, ok := seen[ip]; !ok && isAllowedResolvedIP(ip) {
					seen[ip] = struct{}{}
					fresh = append(fresh, ip)
				}
			}
			if len(fresh) > 0 {
				return d.raceIPs(ctx, host, port, fresh)
			}
		}
	}
	return netip.Addr{}, errors.New("no usable candidate IPs")
}

func (d *Dialer) raceIPs(ctx context.Context, host, port string, candidates []netip.Addr) (netip.Addr, error) {
	return d.raceIPsWithConfig(ctx, host, port, candidates, clientTLSConfig)
}

func (d *Dialer) raceIPsWithConfig(ctx context.Context, host, port string, candidates []netip.Addr, makeTLS func(string) *tls.Config) (netip.Addr, error) {
	type probeRes struct {
		ip  netip.Addr
		err error
	}
	pctx, cancel := context.WithTimeout(ctx, d.opts.ProbeTimeout)
	defer cancel()
	ch := make(chan probeRes, len(candidates))
	tlsCfg := makeTLS(host)
	for _, ip := range candidates {
		go func(addr netip.Addr) {
			c, err := d.dialVerifiedTLS(pctx, "tcp", net.JoinHostPort(addr.String(), port), tlsCfg)
			if err == nil {
				_ = c.Close()
			}
			ch <- probeRes{ip: addr, err: err}
		}(ip)
	}
	for range candidates {
		res := <-ch
		if res.err == nil {
			cancel()
			return res.ip, nil
		}
	}
	return netip.Addr{}, errors.New("all candidate IPs failed")
}

type dohResponse struct {
	Status int `json:"Status"`
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

func (d *Dialer) ResolveDoH(ctx context.Context, host string) ([]netip.Addr, error) {
	return d.ResolveDoHFrom(ctx, host, d.opts.DoHURL)
}

func parseDoHAnswers(body io.Reader, recordType int) ([]netip.Addr, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil {
		return nil, err
	}
	var parsed dohResponse
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Status != 0 {
		return nil, errors.New("invalid doh response")
	}
	var out []netip.Addr
	for _, ans := range parsed.Answer {
		if ans.Type != recordType {
			continue
		}
		if ip, err := netip.ParseAddr(strings.TrimSpace(ans.Data)); err == nil && ip.Is4() == (recordType == 1) && !ip.Is4In6() && isAllowedResolvedIP(ip) {
			out = append(out, ip)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("doh returned no usable IPs")
	}
	return out, nil
}

type ProbeResult struct {
	Host                  string `json:"host"`
	Mode                  string `json:"mode"`
	OK                    bool   `json:"ok"`
	ConnectMs             int64  `json:"connectMs"`
	RecommendedChunkBytes int64  `json:"recommendedChunkBytes"`
	ErrorCode             string `json:"errorCode,omitempty"`
}

// Probe measures TLS handshake latency (including a HEAD request for proxies) across configured hosts without leaking
// resolved IPs or credentials.
func (d *Dialer) Probe(ctx context.Context, hosts []string) []ProbeResult {
	results := make([]ProbeResult, len(hosts))
	var proxy *http.Transport
	mode := "direct"
	if d.opts.ProxyURL != "" {
		mode = "proxy"
		proxy = d.Transport()
		defer proxy.CloseIdleConnections()
	} else if d.opts.DoHURL != "" || len(d.opts.CandidateIPs) > 0 {
		mode = "optimized"
	}
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func(idx int, host string) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, d.opts.ProbeTimeout)
			defer cancel()
			start := time.Now()
			err := d.probeHost(pctx, host, proxy)
			ms := time.Since(start).Milliseconds()
			if err != nil {
				results[idx] = ProbeResult{Host: host, Mode: mode, OK: false, ConnectMs: ms, RecommendedChunkBytes: config.DefaultChunkBytes, ErrorCode: "CONNECT_FAILED"}
				return
			}
			results[idx] = ProbeResult{Host: host, Mode: mode, OK: true, ConnectMs: ms, RecommendedChunkBytes: RecommendedChunkBytes(ms)}
		}(i, h)
	}
	wg.Wait()
	return results
}

func (d *Dialer) probeHost(ctx context.Context, host string, proxy *http.Transport) error {
	addr := net.JoinHostPort(host, "443")
	if proxy == nil {
		conn, err := d.DialTLSContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	// RoundTrip exercises the configured tunnel and TLS without following redirects.
	// Any HTTP response from the origin proves connectivity.
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+addr+"/", nil)
	if err != nil {
		return err
	}
	resp, err := proxy.RoundTrip(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (d *Dialer) getCached(host string) (netip.Addr, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.cache[host]
	if !ok || d.now().After(e.expires) {
		delete(d.cache, host)
		return netip.Addr{}, false
	}
	return e.ip, true
}

func (d *Dialer) putCached(host string, ip netip.Addr) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cache[host] = cachedEndpoint{ip: ip, expires: d.now().Add(d.opts.CacheTTL)}
}

func (d *Dialer) evict(host string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.cache, host)
}

func isAllowedResolvedIP(ip netip.Addr) bool {
	return ip.IsValid() && ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
}

func isLoopbackHTTP(u *url.URL) bool {
	if u.Scheme != "http" {
		return false
	}
	h := u.Hostname()
	return h == "127.0.0.1" || h == "::1" || h == "localhost"
}
