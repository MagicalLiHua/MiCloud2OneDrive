package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func TestNativeStatusFlushAndFreshDashboard(t *testing.T) {
	f := setup(t, false)
	const status = "/local/native/status"
	const flush = "/mic/gallery/v3/flush"
	for method, path := range map[string]string{"GET": status, "POST": flush} {
		req := f.request(method, path, nil)
		req.Header.Del(keyHeader)
		f.do(req, 401)
	}
	f.do(f.request("POST", status, nil), 405)
	f.do(f.request("GET", flush, nil), 405)
	s := f.get(status)
	if len(s) != 5 || s["galleryActive"] != false || s["textGuard"] != false || s["imageActive"] != false ||
		s["audioActive"] != false || s["sessions"] != float64(0) {
		t.Fatalf("unexpected native status: %v", s)
	}
	_, body := f.do(f.request("POST", flush, nil), 200)
	if string(body) != `{"pending":0}` {
		t.Fatalf("flush returned %s", body)
	}
	dashboard := f.get("/status/dashboard")
	if state.Map(dashboard["auth"])["ttlMs"] != nil {
		t.Fatal("fresh dashboard reported credential lifetime")
	}
	for _, row := range state.Array(dashboard["alerts"]) {
		if state.Map(row)["code"] == "AUTH_TTL" {
			t.Fatal("unconfigured dashboard reported expiring credentials")
		}
	}
}

func TestControlBodyLimit(t *testing.T) {
	f := setup(t, false)
	const limit = 8 << 20
	for _, typ := range []string{"application/json", "application/x-www-form-urlencoded"} {
		for _, extra := range []int{0, 1} {
			prefix, suffix := "field=", ""
			if typ == "application/json" {
				prefix, suffix = `{"field":"`, `"}`
			}
			body := prefix + strings.Repeat("x", limit+extra-len(prefix)-len(suffix)) + suffix
			req := httptest.NewRequest("POST", "/mic/gallery/v3/flush", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set(keyHeader, f.key)
			req.Header.Set("Content-Type", typ)
			if typ == "application/x-www-form-urlencoded" {
				req.ContentLength = -1 // streamed body without a size hint
			}
			rec := httptest.NewRecorder()
			f.api.ServeHTTP(rec, req)
			want := 200
			if extra != 0 {
				want = 413
			}
			if rec.Code != want {
				t.Errorf("%s bytes=%d: status %d, want %d", typ, len(body), rec.Code, want)
			}
		}
	}
}

const cameraJSON = `[{"serverId":"11","name":"Camera","localPath":"DCIM/Camera","attributes":1}]`

func TestNativeAlbumSnapshot(t *testing.T) {
	dir := t.TempDir()
	var reader gallery.AlbumReader = NativeAlbumSnapshot{DataDir: dir}
	path := filepath.Join(dir, "gallery-native-albums.json")
	write := func(data string) {
		t.Helper()
		if err := config.WritePrivateFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	rejected := func() {
		t.Helper()
		if rows, err := reader.ReadAlbums(); err == nil || rows != nil {
			t.Fatal("accepted unsafe or malformed inventory")
		}
	}
	rejected()
	write(cameraJSON)
	want, _ := (nativeCamera{}).ReadAlbums()
	if rows, err := reader.ReadAlbums(); err != nil || len(rows) != 1 || rows[0] != want[0] {
		t.Fatal(rows, err)
	}
	write(`{"version":1,"albums":` + strings.Replace(cameraJSON, "Camera", "New", 1) + `}`)
	if rows, err := reader.ReadAlbums(); err != nil || len(rows) != 1 || rows[0].Name != "New" {
		t.Fatal("snapshot not reread", rows, err)
	}
	for _, raw := range []string{"null", `[{}]`, cameraJSON + "{}", strings.Replace(cameraJSON, `"attributes":1`, `"attributes":1,"attributes":2`, 1),
		strings.Replace(cameraJSON, `"attributes":1`, `"attributes":null`, 1), `{"version":2,"albums":[]}`} {
		write(raw)
		rejected()
	}
	write(cameraJSON)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	rejected()
	write(cameraJSON)
	if err := os.Rename(path, path+".target"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".target", path); err != nil {
		t.Fatal(err)
	}
	rejected()
}

func TestEffectiveRolloutHTTP(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Gallery.Mode = "steady"
	reader := NativeAlbumSnapshot{DataDir: cfg.DataDir}
	write := func(name, data string) {
		t.Helper()
		if err := config.WritePrivateFile(filepath.Join(cfg.DataDir, name), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	start := func(reader gallery.AlbumReader) *Server {
		t.Helper()
		s, err := New(Options{Config: cfg, AlbumReader: reader, Logger: log.New(io.Discard, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
		return s
	}
	check := func(s *Server, mode string) {
		t.Helper()
		for _, path := range []string{"/local/gallery/rollout", "/local/native/status", "/status/dashboard"} {
			req := httptest.NewRequest("GET", path, nil)
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set(keyHeader, s.key)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			var doc state.M
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &doc) != nil {
				t.Fatal(path, rec.Code)
			}
			got, want := doc["mode"], any(mode)
			switch path {
			case "/local/native/status":
				got, want = doc["galleryActive"], mode == "steady"
			case "/status/dashboard":
				got = state.Map(state.Map(doc["data"])["sync"])["mode"]
			}
			if got != want {
				t.Fatalf("%s got %v, want %v", path, got, want)
			}
		}
	}
	check(start(reader), "off")
	write("gallery-steady-root.json", `{"driveId":"drive","folderId":"root"}`)
	write("gallery-albums.json", `{"version":1,"albums":{"11":{"driveId":"drive","folderId":"camera","displayName":"Camera"}},"published":{}}`+"\n")
	check(start(nil), "off")
	check(start(reader), "off")
	write("gallery-native-albums.json", cameraJSON)
	s := start(reader)
	check(s, "steady")
	write("gallery-native-albums.json", "null")
	check(s, "off")
	write("gallery-native-albums.json", cameraJSON)
	check(s, "steady")
	if err := os.Remove(filepath.Join(cfg.DataDir, "gallery-albums.json")); err != nil {
		t.Fatal(err)
	}
	check(s, "off")
}

func TestGalleryReadinessAndTrustedReinit(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Gallery.Mode = "steady"
	write := func(name, data string) {
		t.Helper()
		if err := config.WritePrivateFile(filepath.Join(cfg.DataDir, name), []byte(data)); err != nil {
			t.Fatal("fixture write failed")
		}
	}
	const root = `{"driveId":"drive","folderId":"root"}`
	const pins = `{"version":1,"albums":{"11":{"driveId":"drive","folderId":"camera","displayName":"Camera"}},"published":{}}` + "\n"
	write("gallery-steady-root.json", root)
	reader := NativeAlbumSnapshot{DataDir: cfg.DataDir}
	if _, err := reader.ReadAlbums(); err == nil || err.Error() != gallery.ReasonNativeInvalid {
		t.Fatal("missing native snapshot must yield a bounded reason")
	}
	s, err := New(Options{Config: cfg, AlbumReader: reader, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal("server setup failed")
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	check := func(r GalleryReadiness, reason string) {
		t.Helper()
		mode := "off"
		if reason == "" {
			mode = "steady"
		}
		if r.ConfiguredMode != "steady" || r.EffectiveMode != mode || r.Reason != reason {
			t.Errorf("unexpected readiness; expected %s (%s)", mode, reason)
		}
	}
	check(s.GalleryReadiness(), "GALLERY_MAP_INVALID")
	if galleryPinsReady(cfg.DataDir) {
		t.Fatal("missing map accepted")
	}
	for _, raw := range []string{strings.TrimSuffix(pins, "\n"), strings.Replace(pins, "{", "{\n  ", 1), strings.Replace(pins, `"driveId":"drive","folderId":"camera"`, `"folderId":"camera","driveId":"drive"`, 1), strings.Replace(pins, `"camera"`, `""`, 1)} {
		write("gallery-albums.json", raw)
		if galleryPinsReady(cfg.DataDir) {
			t.Fatal("noncanonical pin map accepted")
		}
		check(s.GalleryReadiness(), "GALLERY_MAP_INVALID")
	}
	write("gallery-albums.json", pins)
	check(s.GalleryReadiness(), gallery.ReasonNativeInvalid)
	write("gallery-native-albums.json", strings.Replace(cameraJSON, `"attributes":1`, `"attributes":17`, 1))
	check(s.ReinitGallery(), "GALLERY_ALBUM_UNBOUND")
	write("gallery-native-albums.json", cameraJSON)
	check(s.GalleryReadiness(), "GALLERY_REINIT_REQUIRED")
	check(s.ReinitGallery(), "")
	check(s.GalleryReadiness(), "")
	write("gallery-albums.json", strings.TrimSuffix(pins, "\n"))
	check(s.GalleryReadiness(), "GALLERY_MAP_INVALID")
	write("gallery-albums.json", pins)
	check(s.GalleryReadiness(), "")
	write("gallery-steady-root.json", strings.Replace(root, "root", "other", 1))
	check(s.GalleryReadiness(), "GALLERY_ROOT_INVALID")
	write("gallery-steady-root.json", root)
	check(s.ReinitGallery(), "GALLERY_ROOT_INVALID")
}
