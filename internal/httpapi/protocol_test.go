package httpapi

import (
	"context"
	"encoding/json"
	"github.com/huali/m2od/internal/provider"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
)

func TestProtocolWiring(t *testing.T) {
	dir := t.TempDir()
	s := &statetest.Store{}
	g, err := gallery.NewService(gallery.Options{Provider: s, Config: config.Default(dir)})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Shutdown()
	p := newProtocols(s, nil, nil, s, g, func() state.M { return state.M{"ttlMs": 7200000} }, nil, dir)
	get := func(path string, params state.M, status int) state.M {
		t.Helper()
		r, ok := p.handle(t.Context(), "GET", path, nil, params, "http://127.0.0.1")
		if !ok || r.StatusCode != status {
			t.Fatalf("%s: handled=%v status=%d", path, ok, r.StatusCode)
		}
		return state.Map(r.Body["data"])
	}
	for _, path := range []string{
		"/mic/appbackup/v2/user/cloud/control/list", "/mic/pdc/v4.1/apps/example/spaces/test/records",
		"/mic/gallery/v3/user/full", "/mic/contact/v3/user/full",
	} {
		get(path, nil, 200)
	}
	get("/mic/appbackup/v2/user/clear", nil, 405)
	get("/mic/appbackup/v1/user/apk/data/file/exists", nil, 405)
	get("/mic/sms/v3/user/bindId/1/full", nil, 503)
	get("/mic/phonecall/v2/user/full", nil, 503)
	if get("/local/note-media/policy", state.M{"type": "note_img"}, 200)["active"] != false {
		t.Fatal("missing owner grant must not allow media writes")
	}
	s.Docs = map[string][]byte{
		"sfs/recorder/state.json": []byte(`{"files":{"1":{"size":15},"2":{"size":20,"status":"deleted"}}}`),
		"notes/state.json":        []byte(`{"entries":{"1":{"type":"note"},"2":{"type":"folder"},"3":{"type":"note","status":"deleted"}}}`),
		"appbackup/state.json":    []byte(`{"devices":{"test":{"size":11}}}`),
	}
	p.prime(t.Context())
	if b := p.breakdown(t.Context()); b.BackupBytes != 11 || b.RecorderBytes != 15 {
		t.Fatal("incorrect byte totals")
	}
	if c := p.counts(t.Context(), nil); c.Recorder == nil || c.Note == nil || *c.Recorder != 1 || *c.Note != 1 {
		t.Fatal("incorrect live counts")
	}
	if err := os.Symlink("absent", filepath.Join(dir, "gallery-steady.disabled")); err != nil {
		t.Fatal(err)
	}
	s.FailRead = true
	d := get("/status/dashboard", nil, 200)
	if state.Map(d["sync"])["killSwitch"] != true || state.Int(state.Map(d["quota"])["usedBytes"]) != 250 ||
		state.Int(state.Map(d["auth"])["ttlMs"]) != 7200000 || s.Writes != 0 {
		t.Fatal("dashboard failed to project local state")
	}
	if got := get("/mic/status/v2/user/records/detail", state.M{"types": []string{"note", "recorder"}}, 200); len(state.Array(got["countList"])) != 0 {
		t.Fatal("missing optional samples must not override native counts")
	}
}

func TestProtocolMediaRevocation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note-media-window.json")
	item := state.M{"type": "note_rec", "sha1": strings.Repeat("a", 40), "size": 6}
	raw, err := json.Marshal(state.M{"items": []state.M{item}, "expiresAt": time.Now().Add(time.Minute).UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivateFile(path, raw); err != nil {
		t.Fatal(err)
	}
	s := &statetest.Store{}
	p := newProtocols(s, nil, nil, s, nil, nil, nil, dir)
	active := func() bool {
		body := statetest.Call(t, p.media, "GET", "/local/note-media/policy", item, 200)
		return state.Map(body["data"])["active"] == true
	}
	if !active() {
		t.Fatal("valid grant inactive")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if active() {
		t.Fatal("deleted grant still active")
	}
}

type retryQuotaStore struct {
	statetest.Store
	calls int
}

func (q *retryQuotaStore) Quota(context.Context) (provider.QuotaInfo, *provider.Error) {
	q.calls++
	if q.calls == 1 {
		return provider.QuotaInfo{}, &provider.Error{Status: 503}
	}
	return provider.QuotaInfo{Total: 7}, nil
}
func TestPrimeRetriesQuota(t *testing.T) {
	q := &retryQuotaStore{}
	p := &protocols{store: &quotaSampler{StorageProvider: q}}
	p.galleryLoaded.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	p.primeWithRetry(ctx, time.Millisecond)
	if q.calls != 2 || p.store.last.Load() == nil || p.store.last.Load().Total != 7 {
		t.Fatal("quota retry failed")
	}
}
