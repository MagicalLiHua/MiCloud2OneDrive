package netdial

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	throughputSampleBytes    = int64(512 << 10) // 512 KiB per candidate
	defaultThroughputTimeout = 5 * time.Second
)

// OptimizeOptions configures optional throughput-based ranking during OptimizeWithOptions.
type OptimizeOptions struct {
	SampleURL string
}

// ThroughputResult records measured download speed for a single candidate IP
// without leaking raw IP addresses when serialized to JSON.
type ThroughputResult struct {
	IP          netip.Addr `json:"-"`
	Host        string     `json:"host"`
	OK          bool       `json:"ok"`
	BytesRead   int64      `json:"bytesRead"`
	ElapsedMs   int64      `json:"elapsedMs"`
	BytesPerSec int64      `json:"bytesPerSec"`
	ErrorCode   string     `json:"errorCode,omitempty"`
}

// ProbeThroughput measures download throughput of up to 512 KiB per candidate
// IP against targetURL while strictly enforcing TLS SNI and full certificate
// verification using HTTP/1.1. Candidates are probed sequentially to avoid
// self-inflicted uplink/downlink contention skewing measurements.
func (d *Dialer) ProbeThroughput(ctx context.Context, targetURL, host string, candidates []netip.Addr) []ThroughputResult {
	results := make([]ThroughputResult, len(candidates))
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		for i, ip := range candidates {
			results[i] = ThroughputResult{
				IP:        ip,
				Host:      host,
				OK:        false,
				ErrorCode: "INVALID_URL",
			}
		}
		return results
	}
	if host == "" {
		host = u.Hostname()
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	timeout := d.opts.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultThroughputTimeout
	}

	for i, ip := range candidates {
		if !isAllowedResolvedIP(ip) {
			results[i] = ThroughputResult{
				IP:        ip,
				Host:      host,
				OK:        false,
				ErrorCode: "DISALLOWED_IP",
			}
			continue
		}
		if ctx.Err() != nil {
			results[i] = ThroughputResult{
				IP:        ip,
				Host:      host,
				OK:        false,
				ErrorCode: "CANCELED",
			}
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, timeout)
		results[i] = d.probeOneThroughput(pctx, u.String(), host, port, ip)
		cancel()
	}
	return results
}

func (d *Dialer) probeOneThroughput(ctx context.Context, targetURL, host, port string, ip netip.Addr) ThroughputResult {
	res := ThroughputResult{IP: ip, Host: host}
	tlsCfg := d.clientTLSConfigH1(host)
	targetAddr := net.JoinHostPort(ip.String(), port)

	tr := &http.Transport{
		ForceAttemptHTTP2:  false,
		DisableKeepAlives:  true,
		DisableCompression: true,
		TLSClientConfig:    tlsCfg,
		DialTLSContext: func(dctx context.Context, network, _ string) (net.Conn, error) {
			return d.dialVerifiedTLS(dctx, network, targetAddr, tlsCfg)
		},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		res.ErrorCode = "INVALID_URL"
		return res
	}
	req.Host = host
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", throughputSampleBytes-1))
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-store")

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		res.ElapsedMs = time.Since(start).Milliseconds()
		res.ErrorCode = "CONNECT_FAILED"
		return res
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		res.ElapsedMs = time.Since(start).Milliseconds()
		res.ErrorCode = "HTTP_ERROR"
		return res
	}

	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, throughputSampleBytes))
	elapsedMs := time.Since(start).Milliseconds()
	res.ElapsedMs = elapsedMs
	res.BytesRead = n
	if err != nil || n == 0 {
		res.ErrorCode = "READ_FAILED"
		return res
	}
	denom := max(elapsedMs, 1)
	res.BytesPerSec = (n * 1000) / denom
	res.OK = true
	return res
}

// RankByThroughput returns a sorted copy of results with successful probes
// ordered fastest-first (highest BytesPerSec, tie-breaking by lowest ElapsedMs).
func RankByThroughput(results []ThroughputResult) []ThroughputResult {
	out := slices.Clone(results)
	slices.SortFunc(out, func(a, b ThroughputResult) int {
		if a.OK != b.OK {
			if a.OK {
				return -1
			}
			return 1
		}
		if !a.OK {
			return 0
		}
		if a.BytesPerSec > b.BytesPerSec {
			return -1
		}
		if a.BytesPerSec < b.BytesPerSec {
			return 1
		}
		if a.ElapsedMs < b.ElapsedMs {
			return -1
		}
		if a.ElapsedMs > b.ElapsedMs {
			return 1
		}
		return 0
	})
	return out
}

func sampleMatchesHost(rawURL, host string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), host)
}
