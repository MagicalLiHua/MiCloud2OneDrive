package webdav_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/huali/m2od/internal/auth"
	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/httpapi"
)

type unavailableDAV struct {
	started chan struct{}
	once    sync.Once
	release context.Context
}

func (d *unavailableDAV) RoundTrip(req *http.Request) (*http.Response, error) {
	d.once.Do(func() { close(d.started) })
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-d.release.Done():
		return nil, errors.New("offline")
	}
}

func TestServerStartsWithUnavailableWebDAV(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Provider = "webdav"
	cfg.WebDAV = config.WebDAVConfig{Endpoint: "https://offline.invalid/dav", RootPath: "MiCloud"}
	// Hold every request (including background priming) until after both
	// local responses. The timeout also bounds a synchronous-startup regression.
	ctx, release := context.WithTimeout(t.Context(), 2*time.Second)
	defer release()
	dav := &unavailableDAV{started: make(chan struct{}), release: ctx}
	s, err := httpapi.New(httpapi.Options{Config: cfg, Transport: dav})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	key, err := auth.LoadOrCreateLocalKey(filepath.Join(cfg.DataDir, "local.key"))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-dav.started:
	case <-ctx.Done():
		t.Fatal("background discovery did not start")
	}
	get := func(path string) int {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		if path != "/health" {
			r.Header.Set("X-MiCloud-Local-Key", key)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	for _, path := range []string{"/health", "/local/admin/status"} {
		if code := get(path); code != 200 || ctx.Err() != nil {
			t.Fatalf("%s blocked on WebDAV or failed: %d, %v", path, code, ctx.Err())
		}
	}
	release()
	if code := get("/mic/status/v2/user/quota"); code != 502 {
		t.Fatalf("offline quota did not fail closed: %d", code)
	}
}
