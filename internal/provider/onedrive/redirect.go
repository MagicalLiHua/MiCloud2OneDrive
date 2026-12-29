package onedrive

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/huali/m2od/internal/provider"
)

var errDownloadURL = errors.New("untrusted download redirect")

// ValidateDownloadURL applies only to unsigned content transfers, never to
// upload sessions or authenticated Graph requests.
func ValidateDownloadURL(raw, region, configuredHost string) error {
	if len(raw) > 16384 || strings.ContainsAny(raw, "#\\") || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errDownloadURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Path == "" || (u.Port() != "" && u.Port() != "443") || strings.HasSuffix(u.Host, ":") {
		return errDownloadURL
	}
	host := strings.ToLower(u.Hostname())
	if len(host) > 253 || strings.ContainsAny(u.Host, "[]") {
		return errDownloadURL
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errDownloadURL
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return errDownloadURL
			}
		}
	}
	var allowed []string
	switch strings.ToLower(region) {
	case "", "global":
		allowed = []string{"my.microsoftpersonalcontent.com", "files.1drv.com", "svc.ms", "sharepoint.com", "spo-msedge.net"}
	case "china", "21vianet":
		allowed = []string{"sharepoint.cn", "files.1drv.cn"}
	default:
		return errDownloadURL
	}
	configuredHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(configuredHost)), ":443")
	for _, domain := range append(allowed, configuredHost) {
		if domain != "" && (host == domain || strings.HasSuffix(host, "."+domain)) {
			return nil
		}
	}
	return errDownloadURL
}

// LastDownloadHost returns only the normalized hostname of the most recently
// contacted signed endpoint. It is not authority for future redirects.
func (c *Client) LastDownloadHost() string {
	host, _ := c.lastDownloadHost.Load().(string)
	return host
}

func redirectStatus(status int) bool {
	switch status {
	case 301, 302, 303, 307, 308:
		return true
	}
	return false
}

func discardControl(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// Graph resolution is always an ordinary GET, including refreshes and probes.
func (c *Client) resolveSignedLocation(ctx context.Context, graphURL string) (string, *http.Response, *provider.Error) {
	tok, err := c.tokens.AccessToken(ctx)
	if err != nil {
		return "", nil, fail(401, "content", "token_unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, graphURL, nil)
	if err != nil {
		return "", nil, fail(400, "content", "bad_request")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := c.doDownload(c.graphStreamHTTP, req)
	if err != nil {
		return "", nil, fail(502, "content", "graph_transport")
	}
	if redirectStatus(resp.StatusCode) {
		loc := resp.Header.Get("Location")
		discardControl(resp)
		if ValidateDownloadURL(loc, c.region.Name, c.region.DownloadHost) != nil {
			return "", nil, fail(502, "content", "untrusted_redirect")
		}
		return loc, nil, nil
	}
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		discardControl(resp)
		return "", nil, mapStatusError("content", resp)
	}
	return "", resp, nil
}

var errDownloadIdle = errors.New("download idle timeout")

type idleBody struct {
	body      io.ReadCloser
	ctx       context.Context
	cancel    context.CancelCauseFunc
	idle      time.Duration
	timer     *time.Timer
	closeBody func() error
	stop      func() bool
}

// One timer per hop, including the response headers and control bodies.
// Cancel the request as well as closing the body to unblock a pending Read.
func (c *Client) doDownload(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	idle := c.downloadIdle
	timer := time.AfterFunc(idle, func() { cancel(errDownloadIdle) })
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cancel(nil)
		return nil, err
	}
	b := &idleBody{body: resp.Body, ctx: ctx, cancel: cancel, idle: idle, timer: timer, closeBody: sync.OnceValue(resp.Body.Close)}
	timer.Reset(idle)
	b.stop = context.AfterFunc(ctx, func() {
		timer.Stop()
		_ = b.closeBody()
	})
	resp.Body = b
	return resp, nil
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 && err == nil {
		b.timer.Reset(b.idle)
	}
	if cause := context.Cause(b.ctx); cause != nil {
		err = cause
	}
	if err != nil {
		b.timer.Stop()
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	b.stop()
	b.cancel(nil)
	return b.closeBody()
}

func (c *Client) signedGET(ctx context.Context, target, span, etag string) (*http.Response, *provider.Error) {
	// The first hop is the Graph Location. Neither the original request nor
	// headers from a previous hop are cloned into the next request.
	for range 3 {
		if ValidateDownloadURL(target, c.region.Name, c.region.DownloadHost) != nil {
			return nil, fail(502, "content", "untrusted_redirect")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, fail(502, "content", "bad_redirect")
		}
		req.Header.Set("Cache-Control", "no-store")
		req.Header.Set("Accept-Encoding", "identity")
		if span != "" {
			req.Header.Set("Range", span)
		}
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		c.lastDownloadHost.Store(strings.Clone(strings.ToLower(req.URL.Hostname())))
		resp, err := c.doDownload(c.downloadHTTP, req)
		if err != nil {
			return nil, fail(502, "content", "download_transport")
		}
		if !redirectStatus(resp.StatusCode) {
			return resp, nil
		}
		target = resp.Header.Get("Location")
		discardControl(resp)
	}
	return nil, fail(502, "content", "redirect_limit")
}

// Generation, rather than URL equality, coalesces simultaneous refreshes
// even when Graph returns an identical signed URL.
type downloadSource struct {
	client     *Client
	graphURL   string
	header     string // original caller span, not the speculative probe
	mu         sync.Mutex
	signedURL  string
	generation int
}

func (s *downloadSource) refresh(ctx context.Context, generation int) (*http.Response, *provider.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation != s.generation {
		return nil, nil
	}
	target, direct, pe := s.client.resolveSignedLocation(ctx, s.graphURL)
	if pe != nil || direct != nil {
		return direct, pe
	}
	s.signedURL = target
	s.generation++
	return nil, nil
}

func retryDelay(header string, attempt int) time.Duration {
	const maximum = 5 * time.Second
	header = strings.TrimSpace(header)
	if sec, err := strconv.ParseUint(header, 10, 64); err == nil {
		return time.Duration(min(sec, 5)) * time.Second
	}
	if when, err := http.ParseTime(header); err == nil {
		return min(maximum, max(0, time.Until(when)))
	}
	return time.Duration(attempt+1) * 150 * time.Millisecond
}

type downloadBudget struct {
	retries   int
	refreshed bool
	restarted bool
}

func (b *downloadBudget) retry(ctx context.Context, after string) bool {
	if b.retries >= maxPartRetries-1 {
		return false
	}
	d := retryDelay(after, b.retries)
	b.retries++
	return sleepCtx(ctx, d)
}

// openGET is only used before publication. Initial resolution and link
// refresh may both yield inline Graph content. Restart an incomplete prefix
// once using the original request, never the probe span. The bool tells the
// caller to process the result as a single response, not a parallel probe.
func (s *downloadSource) openGET(ctx context.Context, span, etag string, b *downloadBudget) (*http.Response, bool, *provider.Error) {
	var resp *http.Response
	var pe *provider.Error
	if s.signedURL == "" {
		s.signedURL, resp, pe = s.client.resolveSignedLocation(ctx, s.graphURL)
		if pe != nil {
			return nil, true, pe
		}
	}
	if resp == nil {
		var inline bool
		resp, inline, pe = s.get(ctx, span, etag, b)
		if !inline || pe != nil {
			return resp, inline, pe
		}
	}
	if resp.StatusCode == http.StatusPartialContent && !coversRequest(resp.Header, s.header) && !b.restarted {
		b.restarted = true
		_ = resp.Body.Close()
		s.signedURL, resp, pe = s.client.resolveSignedLocation(ctx, s.graphURL)
		if pe == nil && resp == nil {
			resp, _, pe = s.get(ctx, s.header, etag, b)
		}
	}
	return resp, true, pe
}

// get returns a direct response only on refresh. Part workers cannot splice
// a direct response into an already-started transfer.
func (s *downloadSource) get(ctx context.Context, span, etag string, b *downloadBudget) (*http.Response, bool, *provider.Error) {
	for {
		if ctx.Err() != nil {
			return nil, false, fail(502, "content", "canceled")
		}
		s.mu.Lock()
		target, generation := s.signedURL, s.generation
		s.mu.Unlock()
		resp, pe := s.client.signedGET(ctx, target, span, etag)
		if pe != nil {
			if pe.Code == "download_transport" && b.retry(ctx, "") {
				continue
			}
			return nil, false, pe
		}
		status := resp.StatusCode
		if status == 200 || status == 206 {
			return resp, false, nil
		}
		discardControl(resp)
		switch status {
		case 401, 403, 404, 410, 416:
			if !b.refreshed {
				b.refreshed = true
				direct, pe := s.refresh(ctx, generation)
				if pe != nil || direct != nil {
					return direct, true, pe
				}
				continue
			}
			// A failed signed link is not proof of an absent storage object.
			if status == 404 {
				return nil, false, fail(502, "content", "signed_not_found")
			}
		case 412:
			return nil, false, fail(412, "content", "etag_mismatch")
		default:
			if (status == 429 || status >= 500) && b.retry(ctx, resp.Header.Get("Retry-After")) {
				continue
			}
		}
		return nil, false, mapStatusError("content", resp)
	}
}
