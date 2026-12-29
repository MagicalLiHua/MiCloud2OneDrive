package httpapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider/onedrive"
)

type staticTokenSource string

func (s staticTokenSource) AccessToken(context.Context) (string, error) { return string(s), nil }

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockHTTPResp(status int, h http.Header, body []byte) *http.Response {
	if h == nil {
		h = make(http.Header)
	}
	if body != nil && h.Get("Content-Length") == "" {
		h.Set("Content-Length", fmt.Sprintf("%d", len(body)))
	}
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        h,
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(bytes.NewReader(body)),
	}
}

// TestProxyPreserveAndClear verifies omitted proxyUrl keeps a saved hidden
// proxy while explicit clearProxy removes it and conflicting fields fail.
func TestProxyPreserveAndClear(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default(dir)
	cfg.NetDial.ProxyURL = "http://127.0.0.1:8888"
	cfgPath := filepath.Join(dir, "m2od-core.json")
	raw, _ := json.Marshal(cfg)
	if err := config.WritePrivateFile(cfgPath, raw); err != nil {
		t.Fatal(err)
	}
	r, err := newRuntime(cfg, cfgPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()

	res := r.updateNetwork(map[string]any{
		"chunkBytes":          json.Number("2621440"),
		"downloadConcurrency": json.Number("4"),
		"dohPreset":           "system",
		"cacheMaxBytes":       json.Number("0"),
	})
	data, _ := res.Body["data"].(map[string]any)
	if res.StatusCode != 200 || data["hasProxy"] != true || r.cfg.NetDial.ProxyURL != "http://127.0.0.1:8888" {
		t.Fatalf("expected proxy preserved, got status=%d body=%v url=%q", res.StatusCode, res.Body, r.cfg.NetDial.ProxyURL)
	}

	bad := r.updateNetwork(map[string]any{
		"chunkBytes": json.Number("2621440"),
		"clearProxy": true,
		"proxyUrl":   "http://127.0.0.1:9999",
	})
	if bad.StatusCode != 400 || r.cfg.NetDial.ProxyURL != "http://127.0.0.1:8888" {
		t.Fatalf("expected 400 on conflicting clearProxy, got %d %q", bad.StatusCode, r.cfg.NetDial.ProxyURL)
	}

	omitted := r.updateNetwork(map[string]any{
		"chunkBytes": json.Number("2621440"),
		"clearProxy": true,
	})
	omittedData, _ := omitted.Body["data"].(map[string]any)
	if omitted.StatusCode != 200 || omittedData["hasProxy"] != false || r.cfg.NetDial.ProxyURL != "" {
		t.Fatalf("clearProxy without proxyUrl failed: %v", omitted)
	}
	restored := r.updateNetwork(map[string]any{
		"chunkBytes": json.Number("2621440"),
		"proxyUrl":   cfg.NetDial.ProxyURL,
	})
	if restored.StatusCode != 200 || r.cfg.NetDial.ProxyURL != cfg.NetDial.ProxyURL {
		t.Fatal("failed to restore proxy")
	}

	cleared := r.updateNetwork(map[string]any{
		"chunkBytes": json.Number("2621440"),
		"clearProxy": true,
		"proxyUrl":   "",
	})
	clearedData, _ := cleared.Body["data"].(map[string]any)
	if cleared.StatusCode != 200 || clearedData["hasProxy"] != false || r.cfg.NetDial.ProxyURL != "" {
		t.Fatalf("expected proxy cleared, got status=%d body=%v url=%q", cleared.StatusCode, cleared.Body, r.cfg.NetDial.ProxyURL)
	}
}

// TestLoopbackLocalhostOriginAndAdminReadiness verifies localhost listenAddr
// advertises canonical 127.0.0.1 media origins and exposes Gallery readiness.
func TestLoopbackLocalhostOriginAndAdminReadiness(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default(dir)
	cfg.ListenAddr = "localhost:16888"
	cfg.Gallery.Mode = "steady"
	srv, err := New(Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(t.Context())
	if srv.origin != "http://127.0.0.1:16888" {
		t.Fatalf("expected canonical origin http://127.0.0.1:16888, got %q", srv.origin)
	}

	rawKey, err := os.ReadFile(filepath.Join(dir, "local.key"))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/local/admin/status", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set(keyHeader, strings.TrimSpace(string(rawKey)))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Data struct {
			Version string `json:"version"`
			Config  struct {
				Gallery struct {
					ConfiguredMode string `json:"configuredMode"`
					EffectiveMode  string `json:"effectiveMode"`
					Reason         string `json:"reason"`
				} `json:"gallery"`
			} `json:"config"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Data.Version != Version {
		t.Fatalf("version mismatch: %q != %q", payload.Data.Version, Version)
	}
	if payload.Data.Config.Gallery.ConfiguredMode != "steady" || payload.Data.Config.Gallery.EffectiveMode != "off" || payload.Data.Config.Gallery.Reason == "" {
		t.Fatalf("unexpected gallery readiness: %+v", payload.Data.Config.Gallery)
	}
}

// TestCrossLanguageUploadTokenRegexes verifies Go's upload ID format directly
// against the regexes declared in all four Android validators.
func TestCrossLanguageUploadTokenRegexes(t *testing.T) {
	validators := []string{
		"../../android/src/io/github/huali/micloud2onedrive/GalleryWire.java",
		"../../android/src/io/github/huali/micloud2onedrive/GalleryHooks.java",
		"../../android/src/io/github/huali/micloud2onedrive/TransferGuard.java",
		"../../android/src/io/github/huali/micloud2onedrive/GalleryPilotAlbum.java",
	}
	tokenRe := regexp.MustCompile(`upl_\[[^\]]+\]\{\d+\}`)
	sample := "upl_0123456789abcdef01234567"
	for _, rel := range validators {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		expr := tokenRe.FindString(string(raw))
		if expr == "" {
			t.Fatalf("no upl_ regex in %s", rel)
		}
		re, err := regexp.Compile("^" + expr + "$")
		if err != nil {
			t.Fatalf("compile %q from %s: %v", expr, rel, err)
		}
		if !re.MatchString(sample) {
			t.Fatalf("%s regex %q rejects 24-hex token", rel, expr)
		}
	}
	uploadGo, err := os.ReadFile("../protocol/gallery/upload.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(uploadGo), "var b [12]byte") {
		t.Fatal("gallery/upload.go must generate 12-byte (24-hex) upload tokens")
	}
}

// TestOneDriveRedirectHostsNoGraphRangeContract exercises realistic 302 redirects
// to files.1drv.com (original) and svc.ms (thumbnail) with Graph rejecting Range.
func TestOneDriveRedirectHostsNoGraphRangeContract(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0xff, 0xd9}
	orig := bytes.Repeat([]byte("0123456789abcdef"), (6<<20)/16)
	sum := sha1.Sum(orig)
	origSHA := hex.EncodeToString(sum[:])

	var signedAuthLeaked atomic.Bool
	var graphSawRange, sawPart atomic.Bool
	var graphCalls atomic.Int32
	tr := rtFunc(func(r *http.Request) (*http.Response, error) {
		host := strings.ToLower(r.URL.Hostname())
		if host == "graph.microsoft.com" {
			graphCalls.Add(1)
			if r.Header.Get("Range") != "" {
				graphSawRange.Store(true)
				return mockHTTPResp(400, nil, []byte(`{"error":{"code":"invalidRange"}}`)), nil
			}
			if strings.Contains(r.URL.Path, "/thumbnails/0/medium/content") {
				return mockHTTPResp(302, http.Header{"Location": {"https://abc-mediap.svc.ms/thumb?tempauth=ok"}}, nil), nil
			}
			if strings.HasSuffix(r.URL.Path, "/content") {
				return mockHTTPResp(302, http.Header{"Location": {"https://b0mpua-by3301.files.1drv.com/item?tempauth=ok"}}, nil), nil
			}
		}
		if host == "abc-mediap.svc.ms" {
			if r.Header.Get("Authorization") != "" {
				signedAuthLeaked.Store(true)
			}
			return mockHTTPResp(200, http.Header{"Content-Type": {"image/jpeg"}}, jpeg), nil
		}
		if host == "b0mpua-by3301.files.1drv.com" {
			if r.Header.Get("Authorization") != "" {
				signedAuthLeaked.Store(true)
			}
			h := make(http.Header)
			h.Set("ETag", "\"v1\"")
			h.Set("Accept-Ranges", "bytes")
			if rg := r.Header.Get("Range"); rg != "" {
				var start, end int
				if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &start, &end); err == nil && start >= 0 && end < len(orig) && start <= end {
					if start > 0 {
						sawPart.Store(true)
					}
					h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(orig)))
					return mockHTTPResp(206, h, orig[start:end+1]), nil
				}
			}
			return mockHTTPResp(200, h, orig), nil
		}
		return mockHTTPResp(404, nil, nil), nil
	})
	region, err := config.RegionProfile("global")
	if err != nil {
		t.Fatal(err)
	}
	client, err := onedrive.New(onedrive.Options{
		Region:              region,
		Tokens:              staticTokenSource("test-token"),
		StateDir:            t.TempDir(),
		HTTPClient:          &http.Client{Transport: tr},
		Unsigned:            &http.Client{Transport: tr},
		DownloadConcurrency: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	rc, status, _, pe := client.OpenContent(t.Context(), "item1", "")
	if pe != nil || status != 200 {
		t.Fatalf("OpenContent failed: status=%d err=%v", status, pe)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	gotSum := sha1.Sum(got)
	if len(got) != len(orig) || hex.EncodeToString(gotSum[:]) != origSHA {
		t.Fatalf("original mismatch: got=%d want=%d", len(got), len(orig))
	}
	if !sawPart.Load() {
		t.Fatal("expected a non-probe signed Range request")
	}
	if graphSawRange.Load() {
		t.Fatal("Graph /content received a Range header")
	}
	if signedAuthLeaked.Load() {
		t.Fatal("Authorization header leaked to signed download host")
	}
	if host := client.LastDownloadHost(); host != "b0mpua-by3301.files.1drv.com" {
		t.Fatalf("unexpected LastDownloadHost: %q", host)
	}
	if err := onedrive.ValidateDownloadURL("https://abc-mediap.svc.ms/thumb", "global", "my.microsoftpersonalcontent.com"); err != nil {
		t.Fatalf("svc.ms rejected: %v", err)
	}
	if graphCalls.Load() == 0 {
		t.Fatal("expected Graph calls")
	}
}
