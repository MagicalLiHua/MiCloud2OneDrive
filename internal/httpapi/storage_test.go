package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func TestDriveAndNamespacePointerReadback(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Gallery.DriveID = "drive-2"
	cfg.Gallery.StorageNamespace = "approot"
	const path = "/v1.0/drives/drive-2/special/approot:/MiCloud/gallery/state.json:/content"
	var saved []byte
	rt, err := newRuntime(cfg, "", tokenExchange(func(r *http.Request) (*http.Response, error) {
		if r.URL.EscapedPath() != path || r.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("wrong Graph location or cache policy: %s", r.URL.EscapedPath())
		}
		code := http.StatusOK
		if r.Method == "PUT" {
			defer r.Body.Close()
			saved, _ = io.ReadAll(r.Body)
			code = http.StatusCreated
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(saved))}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()
	if rt.importRclone(state.M{"clientId": "demo-client", "tokenJson": imported}).StatusCode != 200 {
		t.Fatal("import failed")
	}
	store := newCloudStore(rt)
	if e := store.PutJSONAtomic(t.Context(), ledger.GalleryHead, state.M{"test": true}); e != nil {
		t.Fatal(e)
	}
	data, err := store.ReadBytes(t.Context(), ledger.GalleryHead, 64)
	if err != nil || string(data) != `{"test":true}` {
		t.Fatal("pointer read from different namespace", err)
	}
}
