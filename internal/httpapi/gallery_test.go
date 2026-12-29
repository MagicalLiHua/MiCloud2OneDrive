package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/provider"
)

func TestGalleryDiskAdapters(t *testing.T) {
	dir := t.TempDir()
	disk := galleryDisk(dir)
	if stage, err := disk.NewStage(strings.NewReader("short"), 9<<20); err == nil || stage != nil {
		t.Fatal("partial stage escaped")
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "staging")); err != nil || len(entries) != 0 {
		t.Fatal("failed to clean up partial stage")
	}
	stage, err := disk.NewStage(strings.NewReader("abc"), 3)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(stage.Reader()); err != nil || string(data) != "abc" {
		t.Fatal("invalid stage")
	}
	if err := stage.Cleanup(); err != nil {
		t.Fatal(err)
	}

	if _, err := disk.OpenJournal("../outside"); err == nil {
		t.Fatal("accepted a non-operation ID")
	}
	id := strings.Repeat("a", 64)
	j, err := disk.OpenJournal(id)
	if err != nil {
		t.Fatal(err)
	}
	body := ledger.JournalBody{OperationID: id, Seq: 1, Stamp: strings.Repeat("b", 64), Phase: "create"}
	first, _ := json.Marshal(body.Seal())
	if err := j.Append(nil, first); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = disk.OpenJournal(id)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if last, err := j.Last(); err != nil || !bytes.Equal(last, first) {
		t.Fatal("could not resume journal")
	}
	body.Seq, body.Phase = 2, "chunk"
	next, _ := json.Marshal(body.Seal())
	if j.Append(nil, next) == nil || j.Append(bytes.Replace(first, []byte("create"), []byte("chunk"), 1), next) == nil {
		t.Fatal("stale or modified precondition accepted")
	}
	if err := j.Append(first, next); err != nil {
		t.Fatal(err)
	}
	if err := j.Remove(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "stream-journals")); err != nil || len(entries) != 0 {
		t.Fatal("completed journal retained")
	}
}

// No writable methods are supplied; any mutation during replay fails the test.
type galleryReplayStore struct {
	provider.StorageProvider
	plan ledger.Plan
}

func (s galleryReplayStore) GetJSON(_ context.Context, path string, out any) (bool, *provider.Error) {
	if path != ledger.GalleryHead {
		return false, nil
	}
	raw, _ := json.Marshal(s.plan.Pointer)
	if json.Unmarshal(raw, out) != nil {
		return false, &provider.Error{Status: 502}
	}
	return true, nil
}
func (s galleryReplayStore) ReadBytes(_ context.Context, path string, limit int) ([]byte, error) {
	if path != s.plan.Path {
		return nil, fs.ErrNotExist
	}
	if len(s.plan.Bytes) > limit {
		return nil, ledger.ErrDelta
	}
	return s.plan.Bytes, nil
}
func (s galleryReplayStore) PutBytesAtomic(context.Context, string, []byte, string) error {
	panic("unexpected write")
}

func TestReadOnlyGalleryReplay(t *testing.T) {
	state := gallery.Row{"albums": gallery.Row{}, "thumbnails": gallery.Row{}, "tagCounter": 1, "idCounter": 1,
		"items": gallery.Row{"1": gallery.Row{"id": "1", "type": "video", "size": 42, "_cloudpierItemId": "private"}}}
	plan, err := ledger.EncodeBase(state, "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	store := galleryReplayStore{plan: plan}
	got, err := verifyLedger(t.Context(), store)
	if err != nil || got["ok"] != true || got["items"] != 1 || len(got) != 4 {
		t.Fatal(got, err)
	}
	cfg := config.Default(t.TempDir())
	cfg.Gallery.Mode = "steady"
	service, err := newGallery(cfg, store, store, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Shutdown()
	if err := service.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if service.RolloutView()["mode"] != "off" || service.Breakdown().GalleryBytes != 42 {
		t.Fatal("untrusted gallery must stay readable but closed for writes")
	}
	plan.Bytes[0] ^= 1
	if _, err := verifyLedger(t.Context(), store); !errors.Is(err, ledger.ErrDelta) {
		t.Fatal("corrupt ledger verified", err)
	}
}

type nativeCamera struct{}

func (nativeCamera) ReadAlbums() ([]gallery.NativeAlbum, error) {
	return []gallery.NativeAlbum{{ServerID: "11", Name: "Camera", LocalPath: "DCIM/Camera", Attributes: 1}}, nil
}

func TestGalleryRolloutRequiresLocalPinsAndNativeReader(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Gallery.Mode = "steady"
	store := galleryReplayStore{}
	check := func(reader gallery.AlbumReader, want string) {
		t.Helper()
		s, err := newGallery(cfg, store, store, nil, reader)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Shutdown()
		if got := s.RolloutView()["mode"]; got != want {
			t.Fatalf("rollout mode %v, want %s", got, want)
		}
	}
	install := func(name, data string) {
		t.Helper()
		if err := config.WritePrivateFile(filepath.Join(cfg.DataDir, name), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	check(nativeCamera{}, "off")
	install("gallery-steady-root.json", `{"driveId":"drive","folderId":"root"}`)
	check(nativeCamera{}, "off")
	install("gallery-albums.json", `{"version":1,"albums":{},"published":{},"albums":{}}`)
	check(nativeCamera{}, "off")
	install("gallery-albums.json", `{"version":1,"albums":{"11":{"driveId":"drive","folderId":"camera","displayName":"Camera"}},"published":{}}`+"\n")
	check(nil, "off")
	check(nativeCamera{}, "steady")
	install("gallery-steady.disabled", "")
	check(nativeCamera{}, "off")
}

func TestGalleryReinitDuringAccountReplacement(t *testing.T) {
	s := setup(t, false).api
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, path := range []string{"/local/admin/gallery/reinit", "/local/admin/provider/onedrive"} {
		wg.Go(func() {
			<-start
			for range 16 {
				if res := s.serveAdmin(t.Context(), "POST", path, nil); res.StatusCode != 200 {
					t.Errorf("%s failed: %v", path, res)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}
