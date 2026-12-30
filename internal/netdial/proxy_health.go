package netdial

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultProxyHealthProbeURL = "https://login.microsoftonline.com/common/v2.0/.well-known/openid-configuration"

// ProxyHealthOptions configures a bounded, privacy-preserving proxy probe.
type ProxyHealthOptions struct {
	ProxyURL          string
	ProbeURL          string
	SampleURL         string
	MaxSampleBytes    int64
	Timeout           time.Duration
	SlowThresholdKBps float64
}

// ProxyHealthResult intentionally contains no endpoint, error text, or body.
type ProxyHealthResult struct {
	Status       string  `json:"status"`
	Reachable    bool    `json:"reachable"`
	RTTMs        int64   `json:"rttMs"`
	TTFBMs       int64   `json:"ttfbMs"`
	DownloadKBps float64 `json:"downloadKBps"`
	SampledBytes int64   `json:"sampledBytes"`
	HTTPStatus   int     `json:"httpStatus"`
	ErrorCode    string  `json:"errorCode,omitempty"`
}

func (o *ProxyHealthOptions) defaults() {
	if o.ProbeURL == "" {
		o.ProbeURL = defaultProxyHealthProbeURL
	}
	if o.MaxSampleBytes <= 0 {
		o.MaxSampleBytes = 256 << 10
	}
	if o.MaxSampleBytes > 1<<20 {
		o.MaxSampleBytes = 1 << 20
	}
	if o.Timeout <= 0 {
		o.Timeout = 8 * time.Second
	}
	if o.SlowThresholdKBps <= 0 {
		o.SlowThresholdKBps = 250
	}
}

// ProbeProxyHealth probes the configured HTTP proxy and Microsoft HTTPS
// endpoint with strict system certificate and SNI verification.
func ProbeProxyHealth(ctx context.Context, opts ProxyHealthOptions) ProxyHealthResult {
	return probeProxyHealth(ctx, opts, nil)
}

// probeProxyHealth accepts a test transport so TLS test servers can provide a
// private RootCA. Production always calls ProbeProxyHealth with a nil transport.
func probeProxyHealth(ctx context.Context, opts ProxyHealthOptions, base http.RoundTripper) ProxyHealthResult {
	res := ProxyHealthResult{Status: "unreachable"}
	if strings.TrimSpace(opts.ProxyURL) == "" {
		res.Status, res.ErrorCode = "unconfigured", "missing_proxy"
		return res
	}
	opts.defaults()
	proxyURL, err := url.Parse(strings.TrimSpace(opts.ProxyURL))
	scheme := strings.ToLower(proxyURL.Scheme)
	if err != nil || (scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h") || proxyURL.Hostname() == "" {
		res.ErrorCode = "invalid_url"
		return res
	}
	probeURL, ok := validHTTPSURL(opts.ProbeURL)
	if !ok {
		res.ErrorCode = "invalid_url"
		return res
	}
	var sampleURL *url.URL
	if strings.TrimSpace(opts.SampleURL) != "" {
		sampleURL, ok = validHTTPSURL(opts.SampleURL)
		if !ok {
			res.ErrorCode = "invalid_url"
			return res
		}
	}

	client, closeIdle := healthClient(proxyURL, base)
	defer closeIdle()
	pctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	start := time.Now()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, probeURL.String(), nil)
	if err != nil {
		res.ErrorCode = "invalid_url"
		return res
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	res.TTFBMs = time.Since(start).Milliseconds()
	res.RTTMs = res.TTFBMs
	if err != nil {
		res.ErrorCode = healthErrorCode(err)
		return res
	}
	res.HTTPStatus = resp.StatusCode
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.ErrorCode = "http_error"
		return res
	}
	res.Reachable = true
	res.Status = "healthy"
	if sampleURL == nil {
		return res
	}

	sampleReq, err := http.NewRequestWithContext(pctx, http.MethodGet, sampleURL.String(), nil)
	if err != nil {
		res.Reachable, res.Status, res.ErrorCode = false, "unreachable", "sample_failed"
		return res
	}
	sampleReq.Header.Set("Range", "bytes=0-"+itoa(opts.MaxSampleBytes-1))
	sampleReq.Header.Set("Accept-Encoding", "identity")
	sampleStart := time.Now()
	sampleResp, err := client.Do(sampleReq)
	if err != nil {
		res.Reachable, res.Status, res.ErrorCode = false, "unreachable", "sample_failed"
		return res
	}
	if sampleResp.StatusCode != http.StatusOK && sampleResp.StatusCode != http.StatusPartialContent {
		_ = sampleResp.Body.Close()
		res.Reachable, res.Status, res.ErrorCode = false, "unreachable", "sample_failed"
		return res
	}
	n, readErr := io.Copy(io.Discard, io.LimitReader(sampleResp.Body, opts.MaxSampleBytes))
	_ = sampleResp.Body.Close()
	if readErr != nil || n <= 0 {
		res.Reachable, res.Status, res.ErrorCode = false, "unreachable", "sample_failed"
		return res
	}
	res.SampledBytes = n
	seconds := time.Since(sampleStart).Seconds()
	if seconds > 0 {
		res.DownloadKBps = float64(n) / seconds / 1024
	}
	if res.DownloadKBps > 0 && res.DownloadKBps < opts.SlowThresholdKBps {
		res.Status = "slow"
	}
	return res
}

func validHTTPSURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	return u, err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func healthClient(proxyURL *url.URL, base http.RoundTripper) (*http.Client, func()) {
	if base != nil {
		return &http.Client{Transport: base, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, func() {}
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyURL(proxyURL),
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, tr.CloseIdleConnections
}

func healthErrorCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var certErr x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var authorityErr x509.UnknownAuthorityError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	if errors.As(err, &certErr) || errors.As(err, &hostErr) || errors.As(err, &authorityErr) || errors.As(err, &recordErr) || errors.As(err, &alertErr) {
		return "tls_failed"
	}
	return "connect_failed"
}

func itoa(n int64) string {
	if n <= 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
