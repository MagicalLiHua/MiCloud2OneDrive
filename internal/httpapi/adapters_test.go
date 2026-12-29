package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/provider/onedrive"
)

type blobTestToken struct{}

func (blobTestToken) AccessToken(context.Context) (string, error) { return "fixture", nil }

func blobTestStore(t *testing.T, transport roundTripFunc) *cloudStore {
	t.Helper()
	region, err := config.RegionProfile("global")
	if err != nil {
		t.Fatal(err)
	}
	rt := &runtimeState{region: region, cfg: config.Default(t.TempDir()), transport: &liveTransport{override: transport}}
	rt.rawProvider, err = onedrive.New(onedrive.Options{Region: region, StateDir: rt.cfg.DataDir, Tokens: blobTestToken{}, DownloadConcurrency: 3, HTTPClient: &http.Client{Transport: rt.graph(region)}, Unsigned: &http.Client{Transport: rt.transport.h1RoundTripper()}})
	if err != nil {
		t.Fatal(err)
	}
	rt.provider = rt.rawProvider
	return newCloudStore(rt)
}

func TestKSSSignedBlobRangeEngine(t *testing.T) {
	key, err := ledger.BlobPath(strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("abc"), 2<<20)
	var parts, graphs atomic.Int32
	store := blobTestStore(t, func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if strings.HasSuffix(r.URL.Path, ":/content") {
			graphs.Add(1)
			if len(r.Header.Values("Range")) != 0 || r.Header.Get("Authorization") == "" || !strings.HasSuffix(r.URL.Path, key+":/content") {
				t.Error("unexpected Graph path request")
			}
			http.Redirect(w, r, "https://X.Files.1drv.com:443/first", 302)
			return w.Result(), nil
		}
		if len(r.Header.Values("Authorization")) != 0 {
			t.Error("authorization on signed hop")
		}
		if r.URL.Path == "/first" {
			http.Redirect(w, r, "https://x-mediap.svc.ms/final", 307)
			return w.Result(), nil
		}
		start, end, err := ledger.ParseRange(r.Header.Get("Range"), int64(len(data)))
		if err != nil || r.Header.Get("Range") == "" {
			t.Error("missing signed range")
			w.WriteHeader(400)
			return w.Result(), nil
		}
		parts.Add(1)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.WriteHeader(206)
		w.Write(data[start : end+1])
		return w.Result(), nil
	})
	body, err := store.OpenBlob(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	body.Close()
	if err != nil || !bytes.Equal(got, data) || parts.Load() != 3 || graphs.Load() != 1 || store.drive.LastDownloadHost() != "x-mediap.svc.ms" {
		t.Fatalf("full transfer parts=%d graphs=%d err=%v", parts.Load(), graphs.Load(), err)
	}
	body, err = store.OpenBlobRange(t.Context(), key, 7, 31)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(body)
	body.Close()
	if err != nil || !bytes.Equal(got, data[7:32]) || parts.Load() != 4 || graphs.Load() != 2 {
		t.Fatal("bad bounded playback read")
	}
}

func TestKSSRejectsUntrustedOrExpiredRedirect(t *testing.T) {
	for _, url := range []string{"https://evil.example.com/get", "https://org.sharepoint.cn/get", "https://a.files.1drv.com/get"} {
		calls := 0
		store := blobTestStore(t, func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			if strings.HasSuffix(r.URL.Path, ":/content") {
				http.Redirect(w, r, url, 302)
			} else {
				calls++
				w.WriteHeader(404)
			}
			return w.Result(), nil
		})
		_, err := store.OpenBlob(t.Context(), "store/part")
		if err == nil || errors.Is(err, fs.ErrNotExist) || calls != 0 && !strings.Contains(url, "files.1drv.com") {
			t.Fatal("unsafe redirect or ambiguous not-found")
		}
	}
}
