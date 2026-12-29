package onedrive

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/huali/m2od/internal/config"
)

func TestOpenContentParallelRange(t *testing.T) {
	// 9 MiB payload: part 0 (2 MiB) + 4 parallel parts (2+2+2+1 MiB).
	total := int64(9 << 20)
	payload := make([]byte, total)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}

	var flaky atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32
	var rangeCalls atomic.Int32

	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.0/me/drive/items/vid1/content" && r.URL.RawQuery == "" {
			if r.Header.Get("Authorization") == "" {
				t.Error("expected bearer on graph endpoint")
			}
			http.Redirect(w, r, "http://"+r.Host+"/signed/vid1", http.StatusFound)
			return
		}
		if r.URL.Path != "/signed/vid1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("bearer leaked to pre-signed URL")
		}
		span, ok := parseSimpleRange(r.Header.Get("Range"))
		if !ok {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		rangeCalls.Add(1)
		if span.start == 4<<20 && flaky.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		end := span.end
		if end < 0 || end >= total {
			end = total - 1
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", span.start, end, total))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-span.start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[span.start : end+1])
	}, Options{DownloadConcurrency: 4})

	rc, status, hdrs, pe := c.OpenContent(t.Context(), "vid1", "")
	if pe != nil {
		t.Fatalf("OpenContent failed: %v", pe)
	}
	defer rc.Close()
	if status != http.StatusOK || hdrs["Content-Length"] != fmt.Sprintf("%d", total) {
		t.Fatalf("unexpected status/headers: %d %+v", status, hdrs)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes", len(got))
	}
	if rangeCalls.Load() != 6 || flaky.Load() != 2 {
		t.Fatalf("expected 6 range calls with 1 retry (2 attempts on 4 MiB part), got calls=%d flaky=%d", rangeCalls.Load(), flaky.Load())
	}

	// Sub-range >= 4 MiB returns 206 with exact bytes.
	rc2, st2, h2, pe2 := c.OpenContent(t.Context(), "vid1", fmt.Sprintf("bytes=%d-%d", 1<<20, (6<<20)-1))
	if pe2 != nil {
		t.Fatalf("ranged OpenContent failed: %v", pe2)
	}
	defer rc2.Close()
	if st2 != http.StatusPartialContent || h2["Content-Range"] != fmt.Sprintf("bytes %d-%d/%d", 1<<20, (6<<20)-1, total) {
		t.Fatalf("unexpected ranged status/headers: %d %+v", st2, h2)
	}
	got2, err := io.ReadAll(rc2)
	if err != nil || !bytes.Equal(got2, payload[1<<20:6<<20]) {
		t.Fatalf("ranged payload mismatch: err=%v len=%d", err, len(got2))
	}

	// SingleStream opt-out skips Range headers.
	before := rangeCalls.Load()
	rc3, st3, _, pe3 := c.OpenContent(WithSingleStream(t.Context()), "vid1", "")
	if pe3 != nil || st3 != http.StatusOK {
		t.Fatalf("single stream failed: %d %v", st3, pe3)
	}
	got3, err := io.ReadAll(rc3)
	_ = rc3.Close()
	if err != nil || !bytes.Equal(got3, payload) || rangeCalls.Load() != before {
		t.Fatalf("single stream used range or mismatched: err=%v calls=%d->%d", err, before, rangeCalls.Load())
	}
}

func TestOpenContentParallelFallsBackAndRejectsETagChange(t *testing.T) {
	total := int64(5 << 20)
	payload := bytes.Repeat([]byte("A"), int(total))

	// Case 1: server ignores Range and returns 200 OK.
	c1 := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/signed/no-range" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		http.Redirect(w, r, "http://"+r.Host+"/signed/no-range", http.StatusFound)
	}, Options{DownloadConcurrency: 4})
	rc, st, _, pe := c1.OpenContent(t.Context(), "no-range", "")
	if pe != nil || st != http.StatusOK {
		t.Fatalf("200 fallback failed: %d %v", st, pe)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("200 fallback body mismatch: err=%v len=%d", err, len(got))
	}

	// Case 2: ETag changes mid-download -> 412 aborts cleanly.
	c2 := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/signed/etag" {
			http.Redirect(w, r, "http://"+r.Host+"/signed/etag", http.StatusFound)
			return
		}
		span, _ := parseSimpleRange(r.Header.Get("Range"))
		if span.start > 0 {
			if r.Header.Get("If-Match") != `"v1"` {
				t.Errorf("missing If-Match: %q", r.Header.Get("If-Match"))
			}
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		end := min(span.end, total-1)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", span.start, end, total))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[span.start : end+1])
	}, Options{DownloadConcurrency: 4})
	rc2, _, _, pe2 := c2.OpenContent(context.Background(), "etag", "")
	if pe2 != nil {
		t.Fatalf("unexpected open error: %v", pe2)
	}
	_, err = io.ReadAll(rc2)
	_ = rc2.Close()
	if err == nil {
		t.Fatal("expected error on ETag mismatch mid-download")
	}
	_ = config.DefaultChunkBytes
}
