package onedrive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/ledger"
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

func (c *Client) contentURL(itemID string) string {
	return c.driveBase() + "/items/" + url.PathEscape(itemID) + "/content"
}

func probeRange(header string) (byteSpan, bool) {
	span := byteSpan{end: -1}
	if header != "" {
		var ok bool
		span, ok = parseSimpleRange(header)
		if !ok || span.end >= 0 && span.end-span.start < minParallelBytes-1 {
			return byteSpan{}, false
		}
	}
	size := parallelPartBytes
	if span.end >= 0 && span.end-span.start >= largeParallelBytes-1 {
		size = largePartBytes
	}
	if span.start > math.MaxInt64-size {
		return byteSpan{}, false
	}
	return byteSpan{span.start, span.start + size - 1}, true
}

func strongDownloadTag(tag string) bool {
	if len(tag) < 2 || len(tag) > 1024 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}
	for _, r := range tag[1 : len(tag)-1] {
		if r < 0x21 || r == '"' || r == 0x7f {
			return false
		}
	}
	return true
}

func (c *Client) openContentURL(ctx context.Context, graphURL, header string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	target, direct, pe := c.resolveSignedLocation(ctx, graphURL)
	if pe != nil {
		return nil, 0, nil, pe
	}
	if direct != nil {
		// A partial inline response may describe only a prefix. Restart once,
		// authenticated, rather than constructing a reader with no signed URL.
		if direct.StatusCode == 206 && !coversRequest(direct.Header, header) {
			_ = direct.Body.Close()
			target, direct, pe = c.resolveSignedLocation(ctx, graphURL)
			if pe != nil {
				return nil, 0, nil, pe
			}
			ctx = WithSingleStream(ctx)
		}
		if direct != nil {
			return singleResponse(direct, header)
		}
	}
	source := &downloadSource{client: c, graphURL: graphURL, signedURL: target}
	workers := int(c.downloadConcurrency.Load())
	probe, ok := probeRange(header)
	var budget downloadBudget
	if !ok || workers <= 1 || isSingleStream(ctx) {
		return source.single(ctx, header, "", 0, &budget)
	}
	span := fmt.Sprintf("bytes=%d-%d", probe.start, probe.end)
	resp, inline, pe := source.get(ctx, span, "", &budget)
	if pe != nil {
		if !inline && ctx.Err() == nil {
			switch pe.Code {
			case "graph_rejected", "signed_not_found", "graph_error", "download_transport":
				// Some endpoints reject all ranges. Do not repeat even the
				// caller's original Range; slice the full response locally.
				full, _, err := source.get(ctx, "", "", &budget)
				if err != nil {
					return nil, 0, nil, err
				}
				return singleResponse(full, header)
			}
		}
		return nil, 0, nil, pe
	}
	if inline || resp.StatusCode == 200 {
		return singleResponse(resp, header)
	}
	h := copyHeaders(resp.Header)
	start, end, total, valid := parseContentRange(h["Content-Range"])
	if !valid || start != probe.start || end != min(probe.end, total-1) || !matchesContentHeaders(h, end-start+1) {
		_ = resp.Body.Close()
		return nil, 0, nil, fail(502, "content", "invalid_probe")
	}
	finalEnd := total - 1
	if requested, ok := parseSimpleRange(header); ok && requested.end >= 0 {
		finalEnd = min(finalEnd, requested.end)
	}
	tag := h["ETag"]
	if end < finalEnd && (!strongDownloadTag(tag) || finalEnd-start+1 < minParallelBytes) {
		_ = resp.Body.Close()
		return source.single(ctx, header, tag, total, &budget)
	}
	// Buffer one bounded part before publishing headers or starting workers.
	// A truncated first transfer can then restart without duplicating any bytes.
	first, err := readPart(resp.Body, end-start+1)
	if err != nil {
		return source.single(ctx, header, tag, total, &budget)
	}
	status := setSpanHeaders(h, header, start, finalEnd, total)
	if end == finalEnd {
		return io.NopCloser(bytes.NewReader(first)), status, h, nil
	}
	reader := newParallelRangeReader(ctx, source, tag, total, first, end+1, finalEnd, workers, choosePartSize(finalEnd-start+1))
	return reader, status, h, nil
}

func (s *downloadSource) single(ctx context.Context, header, tag string, total int64, b *downloadBudget) (io.ReadCloser, int, map[string]string, *provider.Error) {
	match := ""
	if strongDownloadTag(tag) {
		match = tag
	}
	resp, _, pe := s.get(ctx, header, match, b)
	if pe != nil {
		return nil, 0, nil, pe
	}
	if total != 0 {
		h := copyHeaders(resp.Header)
		mismatch := tag != "" && h["ETag"] != "" && tag != h["ETag"]
		if resp.StatusCode == 206 {
			_, _, got, ok := parseContentRange(h["Content-Range"])
			mismatch = mismatch || !ok || got != total
		} else {
			mismatch = mismatch || !matchesContentHeaders(h, total)
		}
		if mismatch {
			_ = resp.Body.Close()
			return nil, 0, nil, fail(412, "content", "representation_changed")
		}
	}
	return singleResponse(resp, header)
}

func setSpanHeaders(h map[string]string, header string, start, end, total int64) int {
	h["Content-Length"] = strconv.FormatInt(end-start+1, 10)
	if header == "" {
		delete(h, "Content-Range")
		return 200
	}
	h["Content-Range"] = fmtRange(start, end, total)
	return 206
}

func coversRequest(h http.Header, header string) bool {
	start, end, total, ok := parseContentRange(h.Get("Content-Range"))
	if !ok {
		return false
	}
	if header == "" {
		return start == 0 && end == total-1
	}
	wantStart, wantEnd, err := ledger.ParseRange(header, total)
	return err == nil && start == wantStart && end == wantEnd
}

// Leave unknown-length 200s intact: the caller may know the size from its
// ledger and can slice locally without trusting an invented Content-Range.
func singleResponse(resp *http.Response, header string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	h := copyHeaders(resp.Header)
	if resp.StatusCode == 206 {
		start, end, total, ok := parseContentRange(h["Content-Range"])
		if !ok || !coversRequest(resp.Header, header) || !matchesContentHeaders(h, end-start+1) {
			_ = resp.Body.Close()
			return nil, 0, nil, fail(502, "content", "invalid_content_range")
		}
		return resp.Body, setSpanHeaders(h, header, start, end, total), h, nil
	}
	if header != "" && h["Content-Length"] != "" && identityEncoding(h) {
		total, err := strconv.ParseInt(h["Content-Length"], 10, 64)
		if err != nil || total < 0 {
			_ = resp.Body.Close()
			return nil, 0, nil, fail(502, "content", "invalid_length")
		}
		start, end, err := ledger.ParseRange(header, total)
		if err != nil {
			_ = resp.Body.Close()
			return nil, 0, nil, fail(416, "content", "invalid_range")
		}
		if _, err = io.CopyN(io.Discard, resp.Body, start); err != nil {
			_ = resp.Body.Close()
			return nil, 0, nil, fail(502, "content", "short_body")
		}
		body := struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, end-start+1), resp.Body}
		return body, setSpanHeaders(h, header, start, end, total), h, nil
	}
	return resp.Body, 200, h, nil
}

func readPart(body io.ReadCloser, n int64) ([]byte, error) {
	defer body.Close()
	buf := make([]byte, n)
	if _, err := io.ReadFull(body, buf); err != nil {
		return nil, err
	}
	var extra [1]byte
	if _, err := io.ReadFull(body, extra[:]); err != io.EOF {
		return nil, errors.New("invalid part length")
	}
	return buf, nil
}

type byteRangePart struct{ start, end int64 }

// Compute part boundaries lazily; even an enormous reported total cannot
// allocate more than a window of workers plus the current output part.
type parallelRangeReader struct {
	ctx                                context.Context
	cancel                             context.CancelFunc
	source                             *downloadSource
	etag                               string
	total, start, end, partSize, count int64
	workers                            int64
	mu                                 sync.Mutex
	cond                               *sync.Cond
	results                            map[int64][]byte
	head, nextIdx                      int64
	curBuf                             []byte
	curOff                             int
	firstErr                           error
	closed                             bool
	wg                                 sync.WaitGroup
}

func newParallelRangeReader(parent context.Context, source *downloadSource, etag string, total int64, first []byte, start, end int64, workers int, partSize int64) *parallelRangeReader {
	ctx, cancel := context.WithCancel(parent)
	count := (end-start)/partSize + 1
	pr := &parallelRangeReader{ctx: ctx, cancel: cancel, source: source, etag: etag, total: total, curBuf: first, start: start, end: end, partSize: partSize, count: count, workers: min(int64(workers), count), results: make(map[int64][]byte, workers)}
	pr.cond = sync.NewCond(&pr.mu)
	for range pr.workers {
		pr.wg.Add(1)
		go pr.worker()
	}
	return pr
}

func (pr *parallelRangeReader) Read(p []byte) (int, error) {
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
			if pr.head >= pr.count {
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
	pr.wg.Wait()
	return nil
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
		for !pr.closed && pr.firstErr == nil && pr.nextIdx < pr.count && pr.nextIdx-pr.head >= pr.workers {
			pr.cond.Wait()
		}
		if pr.closed || pr.firstErr != nil || pr.nextIdx >= pr.count {
			pr.mu.Unlock()
			return
		}
		idx := pr.nextIdx
		pr.nextIdx++
		pr.mu.Unlock()

		start := pr.start + idx*pr.partSize
		data, err := pr.fetchPart(byteRangePart{start, start + min(pr.partSize-1, pr.end-start)})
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
	span := fmt.Sprintf("bytes=%d-%d", part.start, part.end)
	var budget downloadBudget
	for {
		resp, inline, pe := pr.source.get(pr.ctx, span, pr.etag, &budget)
		if pe != nil {
			return nil, pe
		}
		if inline || resp.StatusCode != 206 {
			_ = resp.Body.Close()
			return nil, fail(502, "content", "unexpected_part_status")
		}
		h := copyHeaders(resp.Header)
		if h["ETag"] != pr.etag {
			_ = resp.Body.Close()
			return nil, fail(412, "content", "part_mismatch")
		}
		start, end, total, ok := parseContentRange(h["Content-Range"])
		if !ok || start != part.start || end != part.end || total != pr.total || !matchesContentHeaders(h, wantLen) {
			_ = resp.Body.Close()
			return nil, fail(502, "content", "part_range_mismatch")
		}
		buf, err := readPart(resp.Body, wantLen)
		if err == nil {
			return buf, nil
		}
		if !budget.retry(pr.ctx, "") {
			return nil, fail(502, "content", "part_read")
		}
	}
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
