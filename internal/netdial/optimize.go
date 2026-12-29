package netdial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/config"
)

const (
	DoHAliDNS = "https://dns.alidns.com/resolve"
	DoHDNSPod = "https://doh.pub/dns-query"

	maxCandidatesPerHost = 12
	maxSelectedIPs       = 4
)

// PresetDoHURL resolves a named DoH preset to its HTTPS DNS-JSON endpoint.
func PresetDoHURL(preset string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "", "system":
		return "", true
	case "alidns":
		return DoHAliDNS, true
	case "dnspod":
		return DoHDNSPod, true
	default:
		return "", false
	}
}

// PresetName maps a DoH URL back to its public preset label.
func PresetName(dohURL string) string {
	switch strings.TrimSpace(dohURL) {
	case "":
		return "system"
	case DoHAliDNS:
		return "alidns"
	case DoHDNSPod:
		return "dnspod"
	default:
		return "custom"
	}
}

type OptimizeResult struct {
	Host                  string   `json:"host"`
	DirectMs              int64    `json:"directMs"`
	BestMs                int64    `json:"bestMs"`
	CandidateCount        int      `json:"candidateCount"`
	SelectedCount         int      `json:"selectedCount"`
	Improved              bool     `json:"improved"`
	RecommendedChunkBytes int64    `json:"recommendedChunkBytes"`
	ErrorCode             string   `json:"errorCode,omitempty"`
	WinningDoH            string   `json:"-"`
	SelectedIPs           []string `json:"-"` // Never expose raw IPs in HTTP responses.
}

type candidateEntry struct {
	ip     netip.Addr
	source string
}

type dohKey struct {
	url, host string
}

type dohLookup struct {
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	ips        []netip.Addr
	err        error
	retryAfter time.Time
}

// ResolveDoHFrom queries a specific HTTPS (or loopback test) DNS-JSON endpoint
// for A and AAAA records concurrently within one timeout window.
func (d *Dialer) ResolveDoHFrom(ctx context.Context, host, dohURL string) ([]netip.Addr, error) {
	if dohURL == "" {
		return nil, errors.New("doh not configured")
	}
	u, err := url.Parse(dohURL)
	if err != nil || (u.Scheme != "https" && !isLoopbackHTTP(u)) || u.User != nil || u.Hostname() == "" {
		return nil, errors.New("invalid dohUrl")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := dohKey{dohURL, strings.ToLower(host)}
	d.mu.Lock()
	now := d.now()
	for k, lookup := range d.lookups {
		if !lookup.retryAfter.IsZero() && !now.Before(lookup.retryAfter) {
			delete(d.lookups, k)
		}
	}
	call := d.lookups[key]
	if call != nil && !call.retryAfter.IsZero() {
		d.mu.Unlock()
		return nil, call.err
	}
	if call == nil {
		// A caller deadline can race the resolver's own timeout. Let the
		// shared query finish and publish its result unless explicitly canceled.
		qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.opts.ProbeTimeout)
		call = &dohLookup{done: make(chan struct{}), cancel: cancel}
		d.lookups[key] = call
		go func() {
			defer cancel()
			call.ips, call.err = d.resolveFamilies(qctx, host, dohURL)
			d.mu.Lock()
			if call.err != nil {
				call.retryAfter = d.now().Add(15 * time.Second)
			} else if d.lookups[key] == call {
				delete(d.lookups, key)
			}
			call.cancel = nil
			close(call.done)
			d.mu.Unlock()
		}()
	}
	call.waiters++
	d.mu.Unlock()
	select {
	case <-ctx.Done():
		d.mu.Lock()
		call.waiters--
		if call.waiters == 0 && call.cancel != nil && ctx.Err() == context.Canceled {
			delete(d.lookups, key)
			call.cancel()
		}
		d.mu.Unlock()
		return nil, ctx.Err()
	case <-call.done:
		return slices.Clone(call.ips), call.err
	}
}

func (d *Dialer) resolveFamilies(ctx context.Context, host, dohURL string) ([]netip.Addr, error) {
	var v4, v6 []netip.Addr
	var err4, err6 error
	var wg sync.WaitGroup
	wg.Go(func() { v4, err4 = d.resolveFamilyFrom(ctx, dohURL, host, "A", 1) })
	wg.Go(func() { v6, err6 = d.resolveFamilyFrom(ctx, dohURL, host, "AAAA", 28) })
	wg.Wait()
	if err4 != nil && err6 != nil {
		return nil, errors.Join(err4, err6)
	}
	return append(v4, v6...), nil
}

// Optimize benchmarks system DNS direct TLS latency against unique public IPs
// returned by dohURLs while preserving strict SNI and certificate verification.
func (d *Dialer) Optimize(ctx context.Context, hosts, dohURLs []string) []OptimizeResult {
	return d.OptimizeWithOptions(ctx, hosts, dohURLs, OptimizeOptions{})
}

// OptimizeWithOptions behaves like Optimize and optionally ranks reachable
// candidates by downloaded throughput when opt.SampleURL matches the host.
func (d *Dialer) OptimizeWithOptions(ctx context.Context, hosts, dohURLs []string, opt OptimizeOptions) []OptimizeResult {
	results := make([]OptimizeResult, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func(idx int, host string) {
			defer wg.Done()
			results[idx] = d.optimizeHost(ctx, host, dohURLs, opt)
		}(i, h)
	}
	wg.Wait()
	return results
}

func (d *Dialer) optimizeHost(ctx context.Context, host string, dohURLs []string, opt OptimizeOptions) OptimizeResult {
	res := OptimizeResult{
		Host:                  host,
		RecommendedChunkBytes: config.DefaultChunkBytes,
	}
	if d.opts.ProxyURL != "" {
		res.ErrorCode = "PROXY_ACTIVE"
		return res
	}
	tlsCfg := d.clientTLSConfig(host)
	addr := net.JoinHostPort(host, "443")

	// Measure system DNS baseline and resolve DoH candidates in parallel.
	var directMs int64
	var directErr error
	var mu sync.Mutex
	var candidates []candidateEntry
	seen := map[netip.Addr]struct{}{}
	addCandidate := func(ip netip.Addr, src string) {
		if !isAllowedResolvedIP(ip) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if _, dup := seen[ip]; dup || len(candidates) >= maxCandidatesPerHost {
			return
		}
		seen[ip] = struct{}{}
		candidates = append(candidates, candidateEntry{ip: ip, source: src})
	}
	for _, raw := range d.opts.CandidateIPs[host] {
		if ip, err := netip.ParseAddr(raw); err == nil {
			addCandidate(ip, "")
		}
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		dctx, cancel := context.WithTimeout(ctx, d.opts.ProbeTimeout)
		defer cancel()
		start := time.Now()
		c, err := d.dialVerifiedTLS(dctx, "tcp", addr, tlsCfg)
		directMs = time.Since(start).Milliseconds()
		directErr = err
		if err == nil {
			_ = c.Close()
		}
	})
	for _, rawURL := range dohURLs {
		ep := strings.TrimSpace(rawURL)
		if ep == "" {
			continue
		}
		wg.Go(func() {
			rctx, cancel := context.WithTimeout(ctx, d.opts.ProbeTimeout)
			defer cancel()
			ips, err := d.ResolveDoHFrom(rctx, host, ep)
			if err != nil {
				return
			}
			for _, ip := range ips {
				addCandidate(ip, ep)
			}
		})
	}
	wg.Wait()

	if directErr == nil {
		res.DirectMs = directMs
		res.BestMs = directMs
		res.RecommendedChunkBytes = RecommendedChunkBytes(directMs)
	}
	res.CandidateCount = len(candidates)
	if len(candidates) == 0 {
		if directErr != nil {
			res.ErrorCode = "CONNECT_FAILED"
		}
		return res
	}

	type scored struct {
		entry candidateEntry
		ms    int64
	}
	var ranked []scored
	var rmu sync.Mutex
	var pwg sync.WaitGroup
	for _, cand := range candidates {
		pwg.Add(1)
		go func(e candidateEntry) {
			defer pwg.Done()
			pctx, cancel := context.WithTimeout(ctx, d.opts.ProbeTimeout)
			defer cancel()
			start := time.Now()
			c, err := d.dialVerifiedTLS(pctx, "tcp", net.JoinHostPort(e.ip.String(), "443"), tlsCfg)
			ms := time.Since(start).Milliseconds()
			if err != nil {
				return
			}
			_ = c.Close()
			rmu.Lock()
			ranked = append(ranked, scored{entry: e, ms: ms})
			rmu.Unlock()
		}(cand)
	}
	pwg.Wait()

	if len(ranked) == 0 {
		if directErr != nil {
			res.ErrorCode = "CONNECT_FAILED"
		}
		return res
	}
	slices.SortFunc(ranked, func(a, b scored) int {
		if a.ms < b.ms {
			return -1
		}
		if a.ms > b.ms {
			return 1
		}
		return 0
	})

	// Keep slow tails out of the striped pool even if one IP beats direct.
	bestMs := ranked[0].ms
	cutoff := max(bestMs*135/100, bestMs+40)
	for i, candidate := range ranked {
		if candidate.ms > cutoff {
			ranked = ranked[:i]
			break
		}
	}

	if opt.SampleURL != "" && sampleMatchesHost(opt.SampleURL, host) {
		candIPs := make([]netip.Addr, len(ranked))
		byIP := make(map[netip.Addr]scored, len(ranked))
		for i, r := range ranked {
			candIPs[i] = r.entry.ip
			byIP[r.entry.ip] = r
		}
		tpRanked := RankByThroughput(d.ProbeThroughput(ctx, opt.SampleURL, host, candIPs))
		var selected []string
		for _, tr := range tpRanked {
			if !tr.OK || len(selected) >= maxSelectedIPs {
				continue
			}
			selected = append(selected, tr.IP.String())
		}
		if len(selected) > 0 {
			top := byIP[tpRanked[0].IP]
			res.Improved = true
			res.BestMs = top.ms
			res.SelectedIPs = selected
			res.SelectedCount = len(selected)
			res.WinningDoH = top.entry.source
			res.RecommendedChunkBytes = RecommendedChunkBytes(top.ms)
			return res
		}
	}

	limit := min(len(ranked), maxSelectedIPs)
	selected := make([]string, limit)
	for i := range limit {
		selected[i] = ranked[i].entry.ip.String()
	}
	res.Improved = directErr != nil || bestMs < directMs
	if res.Improved {
		res.BestMs = bestMs
		res.SelectedIPs = selected
		res.SelectedCount = limit
		res.WinningDoH = ranked[0].entry.source
		res.RecommendedChunkBytes = RecommendedChunkBytes(bestMs)
	}
	return res
}

func (d *Dialer) resolveFamilyFrom(ctx context.Context, dohURL, host, family string, recordType int) ([]netip.Addr, error) {
	u, err := url.Parse(dohURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("name", host)
	q.Set("type", family)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/dns-json")
	req.Header.Set("Cache-Control", "no-store")
	resp, err := d.dohClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("doh http %d", resp.StatusCode)
	}
	return parseDoHAnswers(resp.Body, recordType)
}
