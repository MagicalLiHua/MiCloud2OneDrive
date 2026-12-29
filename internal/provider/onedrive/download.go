package onedrive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/provider"
)

const (
	minParallelBytes   = int64(4 << 20)  // 4 MiB threshold before spawning workers
	parallelPartBytes  = int64(2 << 20)  // 2 MiB per Range request for 4-16 MiB spans
	largeParallelBytes = int64(16 << 20) // 16 MiB threshold for 4 MiB parts
	largePartBytes     = int64(4 << 20)  // 4 MiB per Range request for >= 16 MiB spans
	maxPartRetries     = 3
)

func choosePartSize(totalSpan int64) int64 {
	if totalSpan >= largeParallelBytes {
		return largePartBytes
	}
	return parallelPartBytes
}

type singleStreamKey struct{}

// WithSingleStream opts a request (e.g., thumbnails or small assets) out of
// parallel Range downloads so it completes in a single GET.
func WithSingleStream(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleStreamKey{}, true)
}

func isSingleStream(ctx context.Context) bool {
	v, _ := ctx.Value(singleStreamKey{}).(bool)
	return v
}

func (c *Client) SetDownloadConcurrency(n int) {
	if n < 1 {
		n = 1
	} else if n > 8 {
		n = 8
	}
	c.downloadConcurrency.Store(int64(n))
}

type byteSpan struct {
	start int64
	end   int64 // -1 means open-ended ("bytes=N-")
}

func parseSimpleRange(header string) (byteSpan, bool) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !ok || strings.Contains(raw, ",") {
		return byteSpan{}, false
	}
	left, right, ok := strings.Cut(raw, "-")
	if !ok || left == "" {
		return byteSpan{}, false
	}
	start, err := strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 {
		return byteSpan{}, false
	}
	if right == "" {
		return byteSpan{start: start, end: -1}, true
	}
	end, err := strconv.ParseInt(right, 10, 64)
	if err != nil || end < start {
		return byteSpan{}, false
	}
	return byteSpan{start: start, end: end}, true
}

func parseContentRange(header string) (start, end, total int64, ok bool) {
	raw, prefixOK := strings.CutPrefix(strings.TrimSpace(header), "bytes ")
	if !prefixOK {
		return 0, 0, 0, false
	}
	span, totalStr, slashOK := strings.Cut(raw, "/")
	if !slashOK || totalStr == "*" {
		return 0, 0, 0, false
	}
	left, right, dashOK := strings.Cut(span, "-")
	if !dashOK {
		return 0, 0, 0, false
	}
	var e1, e2, e3 error
	start, e1 = strconv.ParseInt(left, 10, 64)
	end, e2 = strconv.ParseInt(right, 10, 64)
	total, e3 = strconv.ParseInt(totalStr, 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || start < 0 || end < start || total <= end {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

func copyHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Encoding", "Content-Range", "ETag"} {
		if v := strings.Join(h.Values(k), ","); v != "" {
			out[k] = v
		}
	}
	return out
}

func identityEncoding(h map[string]string) bool {
	enc := h["Content-Encoding"]
	return enc == "" || strings.EqualFold(enc, "identity")
}

// resolveSignedLocation sends a single Graph /content request and returns either
// a validated pre-signed download URL (from 302/307) or an inline direct response.
func (c *Client) resolveSignedLocation(ctx context.Context, graphURL, rangeHeader string) (signedURL string, direct *http.Response, pe *provider.Error) {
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
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := c.authHTTP.Do(req)
	if err != nil {
		return "", nil, fail(502, "content", "graph_transport")
	}
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusTemporaryRedirect {
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if !c.trustedURL(loc, c.region.DownloadHost) {
			return "", nil, fail(502, "content", "untrusted_redirect")
		}
		return loc, nil, nil
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		_ = resp.Body.Close()
		return "", nil, mapStatusError("content", resp)
	}
	return "", resp, nil
}

func (c *Client) openContentParallel(ctx context.Context, itemID, rangeHeader string, concurrency int) (io.ReadCloser, int, map[string]string, *provider.Error) {
	span := byteSpan{end: -1}
	hasRange := rangeHeader != ""
	if hasRange {
		var ok bool
		span, ok = parseSimpleRange(rangeHeader)
		if !ok || (span.end >= 0 && span.end-span.start+1 < minParallelBytes) {
			return c.openContentURL(ctx, c.contentURL(itemID), rangeHeader)
		}
	}
	probeSize := parallelPartBytes
	if hasRange && span.end >= 0 {
		probeSize = choosePartSize(span.end - span.start + 1)
	}
	probeEnd := span.start + probeSize - 1
	if span.end >= 0 && span.end < probeEnd {
		probeEnd = span.end
	}
	probeRange := fmt.Sprintf("bytes=%d-%d", span.start, probeEnd)
	graphURL := c.contentURL(itemID)

	signedURL, resp, pe := c.resolveSignedLocation(ctx, graphURL, probeRange)
	if pe != nil {
		return nil, 0, nil, pe
	}
	if signedURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, signedURL, nil)
		if err != nil {
			return nil, 0, nil, fail(502, "content", "bad_redirect")
		}
		req.Header.Set("Cache-Control", "no-store")
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Range", probeRange)
		resp, err = c.rawHTTP.Do(req)
		if err != nil {
			return nil, 0, nil, fail(502, "content", "download_transport")
		}
	}
	if resp.StatusCode == http.StatusOK {
		hdrs := copyHeaders(resp.Header)
		if hasRange {
			return resp.Body, http.StatusOK, hdrs, nil
		}
		return resp.Body, http.StatusOK, hdrs, nil
	}
	if resp.StatusCode != http.StatusPartialContent {
		_ = resp.Body.Close()
		return nil, 0, nil, mapStatusError("content", resp)
	}
	hdrs := copyHeaders(resp.Header)
	if !identityEncoding(hdrs) {
		_ = resp.Body.Close()
		return nil, 0, nil, fail(502, "content", "unexpected_encoding")
	}
	gotStart, gotEnd, total, ok := parseContentRange(hdrs["Content-Range"])
	if !ok || gotStart != span.start {
		_ = resp.Body.Close()
		return nil, 0, nil, fail(502, "content", "invalid_content_range")
	}
	finalEnd := total - 1
	if hasRange && span.end >= 0 && span.end < finalEnd {
		finalEnd = span.end
	}
	outLen := finalEnd - span.start + 1
	outStatus := http.StatusOK
	delete(hdrs, "Content-Range")
	if hasRange {
		outStatus = http.StatusPartialContent
		hdrs["Content-Range"] = fmt.Sprintf("bytes %d-%d/%d", span.start, finalEnd, total)
	}
	hdrs["Content-Length"] = strconv.FormatInt(outLen, 10)
	if gotEnd >= finalEnd {
		return resp.Body, outStatus, hdrs, nil
	}
	workers := concurrency
	if outLen < minParallelBytes || signedURL == "" {
		workers = 1
	}
	partSize := choosePartSize(outLen)
	reader := newParallelRangeReader(ctx, c, graphURL, signedURL, hdrs["ETag"], resp.Body, gotEnd+1, finalEnd, workers, partSize)
	return reader, outStatus, hdrs, nil
}

func (c *Client) contentURL(itemID string) string {
	return c.driveBase() + "/items/" + url.PathEscape(itemID) + "/content"
}

type byteRangePart struct {
	start int64
	end   int64
}

// parallelRangeReader streams the already-open first body immediately while
// prefetching remaining byte ranges with strictly bounded memory (<= workers * partSize).
type parallelRangeReader struct {
	ctx       context.Context
	cancel    context.CancelFunc
	client    *Client
	graphURL  string
	etag      string
	firstBody io.ReadCloser
	firstOnce sync.Once
	firstDone bool
	parts     []byteRangePart
	workers   int

	urlMu     sync.Mutex
	signedURL string

	mu       sync.Mutex
	cond     *sync.Cond
	results  map[int][]byte
	head     int // next part index to hand to Read
	nextIdx  int // next part index for a worker to claim
	curBuf   []byte
	curOff   int
	firstErr error
	closed   bool
	wg       sync.WaitGroup
}

func newParallelRangeReader(parent context.Context, client *Client, graphURL, signedURL, etag string, firstBody io.ReadCloser, remStart, remEnd int64, workers int, partSize int64) *parallelRangeReader {
	ctx, cancel := context.WithCancel(parent)
	if partSize <= 0 {
		partSize = parallelPartBytes
	}
	var parts []byteRangePart
	for pos := remStart; pos <= remEnd; pos += partSize {
		end := min(pos+partSize-1, remEnd)
		parts = append(parts, byteRangePart{start: pos, end: end})
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(parts) {
		workers = len(parts)
	}
	pr := &parallelRangeReader{
		ctx:       ctx,
		cancel:    cancel,
		client:    client,
		graphURL:  graphURL,
		etag:      etag,
		firstBody: firstBody,
		parts:     parts,
		workers:   workers,
		signedURL: signedURL,
		results:   make(map[int][]byte, workers),
	}
	pr.cond = sync.NewCond(&pr.mu)
	for range workers {
		pr.wg.Add(1)
		go pr.worker()
	}
	return pr
}

func (pr *parallelRangeReader) Read(p []byte) (int, error) {
	if !pr.firstDone {
		n, err := pr.firstBody.Read(p)
		if errors.Is(err, io.EOF) {
			pr.firstOnce.Do(func() { _ = pr.firstBody.Close() })
			pr.firstDone = true
			if n > 0 {
				return n, nil
			}
		} else {
			return n, err
		}
	}
	for {
		if pr.curOff < len(pr.curBuf) {
			n := copy(p, pr.curBuf[pr.curOff:])
			pr.curOff += n
			if pr.curOff >= len(pr.curBuf) {
				pr.curBuf = nil
				pr.curOff = 0
			}
			return n, nil
		}
		pr.mu.Lock()
		for {
			if pr.closed {
				pr.mu.Unlock()
				return 0, io.ErrClosedPipe
			}
			if buf, ok := pr.results[pr.head]; ok {
				delete(pr.results, pr.head)
				pr.head++
				pr.curBuf = buf
				pr.curOff = 0
				pr.cond.Broadcast()
				pr.mu.Unlock()
				break
			}
			if pr.firstErr != nil {
				err := pr.firstErr
				pr.mu.Unlock()
				return 0, err
			}
			if pr.head >= len(pr.parts) {
				pr.mu.Unlock()
				return 0, io.EOF
			}
			pr.cond.Wait()
		}
	}
}

func (pr *parallelRangeReader) Close() error {
	pr.mu.Lock()
	if !pr.closed {
		pr.closed = true
		clear(pr.results)
		pr.cond.Broadcast()
	}
	pr.mu.Unlock()
	pr.cancel()
	if pr.firstBody != nil {
		pr.firstOnce.Do(func() { _ = pr.firstBody.Close() })
	}
	pr.wg.Wait()
	return nil
}

func (pr *parallelRangeReader) currentURL() string {
	pr.urlMu.Lock()
	defer pr.urlMu.Unlock()
	return pr.signedURL
}

func (pr *parallelRangeReader) refreshURL(failedURL string) (string, error) {
	pr.urlMu.Lock()
	defer pr.urlMu.Unlock()
	if pr.signedURL != failedURL && pr.signedURL != "" {
		return pr.signedURL, nil
	}
	loc, direct, pe := pr.client.resolveSignedLocation(pr.ctx, pr.graphURL, "")
	if direct != nil {
		_ = direct.Body.Close()
		return "", errors.New("unexpected direct response on refresh")
	}
	if pe != nil {
		return "", pe
	}
	pr.signedURL = loc
	return loc, nil
}

func (pr *parallelRangeReader) fail(err error) {
	pr.mu.Lock()
	if pr.firstErr == nil {
		pr.firstErr = err
		pr.cancel()
		pr.cond.Broadcast()
	}
	pr.mu.Unlock()
}

func (pr *parallelRangeReader) worker() {
	defer pr.wg.Done()
	for {
		pr.mu.Lock()
		for !pr.closed && pr.firstErr == nil && pr.nextIdx < len(pr.parts) && pr.nextIdx-pr.head >= pr.workers {
			pr.cond.Wait()
		}
		if pr.closed || pr.firstErr != nil || pr.nextIdx >= len(pr.parts) {
			pr.mu.Unlock()
			return
		}
		idx := pr.nextIdx
		pr.nextIdx++
		pr.mu.Unlock()

		data, err := pr.fetchPart(pr.parts[idx])
		if err != nil {
			pr.fail(err)
			return
		}
		pr.mu.Lock()
		if pr.closed || pr.firstErr != nil {
			pr.mu.Unlock()
			return
		}
		pr.results[idx] = data
		pr.cond.Broadcast()
		pr.mu.Unlock()
	}
}

func (pr *parallelRangeReader) fetchPart(part byteRangePart) ([]byte, error) {
	wantLen := part.end - part.start + 1
	rangeHdr := fmt.Sprintf("bytes=%d-%d", part.start, part.end)
	var lastErr error
	refreshed := false
	for attempt := range maxPartRetries {
		if err := pr.ctx.Err(); err != nil {
			return nil, err
		}
		target := pr.currentURL()
		req, err := http.NewRequestWithContext(pr.ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Cache-Control", "no-store")
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Range", rangeHdr)
		if pr.etag != "" && !strings.HasPrefix(pr.etag, "W/") {
			req.Header.Set("If-Match", pr.etag)
		}
		resp, err := pr.client.rawHTTP.Do(req)
		if err != nil {
			lastErr = err
			if !sleepCtx(pr.ctx, time.Duration(attempt+1)*150*time.Millisecond) {
				return nil, pr.ctx.Err()
			}
			continue
		}
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && !refreshed {
			_ = resp.Body.Close()
			refreshed = true
			if _, rerr := pr.refreshURL(target); rerr != nil {
				return nil, rerr
			}
			continue
		}
		if resp.StatusCode == http.StatusPreconditionFailed {
			_ = resp.Body.Close()
			return nil, fail(412, "content", "etag_mismatch")
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			_ = resp.Body.Close()
			lastErr = mapStatusError("content", resp)
			if !sleepCtx(pr.ctx, time.Duration(attempt+1)*200*time.Millisecond) {
				return nil, pr.ctx.Err()
			}
			continue
		}
		if resp.StatusCode != http.StatusPartialContent {
			_ = resp.Body.Close()
			return nil, fail(502, "content", "unexpected_part_status")
		}
		hdrs := copyHeaders(resp.Header)
		if !identityEncoding(hdrs) || (pr.etag != "" && hdrs["ETag"] != "" && hdrs["ETag"] != pr.etag) {
			_ = resp.Body.Close()
			return nil, fail(412, "content", "part_mismatch")
		}
		gotStart, gotEnd, _, ok := parseContentRange(hdrs["Content-Range"])
		if !ok || gotStart != part.start || gotEnd != part.end {
			_ = resp.Body.Close()
			return nil, fail(502, "content", "part_range_mismatch")
		}
		buf := make([]byte, wantLen)
		n, rerr := io.ReadFull(resp.Body, buf)
		_ = resp.Body.Close()
		if rerr != nil || int64(n) != wantLen {
			lastErr = errors.New("short part read")
			if !sleepCtx(pr.ctx, time.Duration(attempt+1)*150*time.Millisecond) {
				return nil, pr.ctx.Err()
			}
			continue
		}
		return buf, nil
	}
	if lastErr == nil {
		lastErr = fail(502, "content", "part_failed")
	}
	return nil, lastErr
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
