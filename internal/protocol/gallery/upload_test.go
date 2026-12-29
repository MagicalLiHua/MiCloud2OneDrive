package gallery

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huali/m2od/internal/provider"
)

type uploadProbe struct {
	*streamProbe
	g                             *galleryFixture
	folder                        provider.Item
	put, lists, creates, cleanups int
	absent                        bool
}

func (p *uploadProbe) ResolveFolder(_ context.Context, req provider.FolderRequest) (provider.Item, *provider.Error) {
	if req.DriveID != "drive" || req.TargetPath != p.pin.TargetPath {
		p.t.Fatal(req)
	}
	if p.absent {
		if req.TargetParentID != "" {
			p.t.Fatal("absent album already pinned")
		}
		if !req.Create {
			return provider.Item{}, &provider.Error{Status: 404, Stage: "album", Code: "album_absent"}
		}
		if p.lists != 2 {
			p.t.Fatal("creation without vacancy refresh")
		}
		p.creates++
		p.absent = false
	} else if req.Create || req.TargetParentID != p.folder.ItemID {
		p.t.Fatal("bound album misresolved")
	}
	r := p.folder
	if p.offset == p.pin.Size {
		r.ChildCount = 1
	}
	return r, nil
}
func (p *uploadProbe) root() provider.Item {
	return provider.Item{OK: true, ItemID: "root", FolderID: "root", ParentID: "gallery", DriveID: "drive", Path: "MiCloud/gallery/albums", Name: "albums", ETag: "eroot", IsFolder: true}
}
func (p *uploadProbe) ListPage(_ context.Context, o provider.ListOptions) (provider.ListResult, *provider.Error) {
	dir := p.folder
	if p.absent {
		dir = p.root()
	}
	if o.FolderPath != dir.Path || !o.Refresh || o.Cursor != "" {
		p.t.Fatal(o)
	}
	p.lists++
	r := provider.ListResult{OK: true, Complete: true, Folder: dir.Path, FolderID: dir.ItemID, DriveID: "drive", UpdatedAt: p.g.now.UnixMilli()}
	if p.offset == p.pin.Size {
		r.Items = []provider.Item{p.row}
	}
	return r, nil
}
func (p *uploadProbe) StatByID(_ context.Context, id string) (provider.Item, *provider.Error) {
	if id == "root" {
		return p.root(), nil
	}
	if id != p.row.ItemID || p.offset != p.pin.Size {
		p.t.Fatal("invalid stat", id)
	}
	p.stats++
	r := p.row
	if p.fault == "stat" {
		r.CTag = "changed"
	}
	return r, nil
}
func (p *uploadProbe) PutSafe(_ context.Context, r provider.PutSafeRequest) (provider.Item, *provider.Error) {
	p.put++
	if p.put != 1 || r.Name != p.pin.Name || r.SHA1 != p.pin.SHA1 || !bytes.Equal(r.Data, p.data) || r.Size > bufferLimit ||
		r.DriveID != "drive" || r.TargetParentID != "parent" || r.TargetPath != p.pin.TargetPath {
		p.t.Fatal("wrong upload")
	}
	p.offset = r.Size
	if p.fault == "lost" {
		return provider.Item{}, &provider.Error{Status: 503}
	}
	return p.row, nil
}
func (p *uploadProbe) UploadChunk(ctx context.Context, id string, start, total int64, part []byte) (provider.UploadSessionReply, *provider.Error) {
	r, e := p.streamProbe.UploadChunk(ctx, id, start, total, part)
	if p.fault == "native" {
		p.g.native[0].Attributes = 17
	}
	return r, e
}

type countedStage struct {
	Stage
	p *uploadProbe
}

func (st countedStage) Cleanup() error { st.p.cleanups++; return st.Stage.Cleanup() }
func (p *uploadProbe) NewStage(r io.Reader, n int64) (Stage, error) {
	st, err := p.store.NewStage(r, n)
	if err != nil {
		return nil, err
	}
	return countedStage{st, p}, nil
}

func newUploadProbe(t *testing.T, size int, absent bool) *uploadProbe {
	g := newGalleryFixture(t)
	p := &uploadProbe{streamProbe: newStreamProbe(t), g: g, absent: absent}
	p.store = FileStore{Dir: g.cfg.DataDir}
	p.data = p.data[:size]
	p.pin.Size = int64(size)
	p.pin.SHA1 = fmt.Sprintf("%x", sha1.Sum(p.data))
	p.row.Size, p.row.SHA1 = p.pin.Size, p.pin.SHA1
	p.folder = provider.Item{OK: true, ItemID: "parent", FolderID: "parent", IsFolder: true, ParentID: "root", Name: "Camera", Path: p.pin.TargetPath, DriveID: "drive", ETag: "folder"}
	if err := os.WriteFile(filepath.Join(p.store.Dir, "gallery-steady-root.json"), []byte(lookupRootJSON), 0600); err != nil {
		t.Fatal(err)
	}
	if !absent {
		initial := AlbumData{Version: 1, Albums: map[string]AlbumPin{"11": {DriveID: "drive", FolderID: "parent", DisplayName: "Camera"}}, Published: map[string]PublishedPin{}}
		raw, _ := albumJSON(initial)
		if err := os.WriteFile(filepath.Join(p.store.Dir, "gallery-albums.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	g.open(Options{Provider: p, Stages: p, Journals: p.store, Intents: p.store})
	return p
}

func (p *uploadProbe) start(status int) Row {
	out := p.g.call("POST", "/full/video", Row{"content": Row{"groupId": "11", "fileName": p.pin.Name, "size": p.pin.Size, "sha1": p.pin.SHA1}}, status)
	if status == 200 && out["fileExists"] != true {
		assertUploadToken(p.t, out)
	}
	return out
}
func (p *uploadProbe) stage() (string, string, UploadReceipt) {
	p.t.Helper()
	r := p.start(200)
	token := text(r["uploadId"])
	draft := object(r["content"])
	id := text(draft["id"])
	if draft["status"] != "temp" || !p.g.service.HasUpload(token) || r["fileExists"] != false || object(r["kss"])["galleryItemId"] != id {
		p.t.Fatal(r)
	}
	receipt, err := p.g.service.AcceptUploadStream(p.t.Context(), token, p.pin.Size, bytes.NewReader(p.data))
	if err != nil || receipt.SHA1 != p.pin.SHA1 {
		p.t.Fatal(err)
	}
	return token, id, receipt
}

func TestGalleryBufferAndStreamCommit(t *testing.T) {
	for _, size := range []int{128, 8 << 20, 9 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			p := newUploadProbe(t, size, size == 128)
			token, id, receipt := p.stage()
			path := "/full/video/" + id + "/storage"
			if size == 128 {
				path = "/full/" + id + "/storage"
			}
			body := Row{"upload_id": token, "commit_meta": receipt.CommitMeta}
			out := p.g.call("POST", path, body, 200)
			if object(out["content"])["status"] != "custom" || p.g.service.state.Items[id]["_cloudpierItemId"] != "item1" || p.lists != 2 || p.stats < 1 {
				t.Fatal(out, p.lists, p.stats)
			}
			if size == 128 && p.creates != 1 {
				t.Fatal("missing absent album bind")
			}
			if size > bufferLimit {
				if !slices.Equal(p.chunks, []int{5 << 20, 4 << 20}) || p.reads != 1 || p.begins != 1 || p.put != 0 || p.cleanups != 1 {
					t.Fatal(p.chunks, p.reads, p.begins, p.put, p.cleanups)
				}
				for _, dir := range []string{"staging", "stream-journals"} {
					if entries, e := os.ReadDir(filepath.Join(p.store.Dir, dir)); e != nil || len(entries) > 0 {
						t.Fatal(dir, entries, e)
					}
				}
			} else if p.put != 1 || p.begins != 0 || p.cleanups != 0 {
				t.Fatal("wrong upload transport")
			}
			if p.g.service.HasUpload(token) || !p.g.service.intentIs("") {
				t.Fatal("retained ticket/intent")
			}
			p.g.call("POST", path, body, 409)
			if r := p.start(200); r["fileExists"] != true || object(r["content"])["id"] != id || p.lists != 2 || p.g.writes != 1 {
				t.Fatal("duplicate ACK or PUT", r)
			}
			if r := p.g.call("GET", path, nil, 200); object(r["kss"])["sha1"] != p.pin.SHA1 {
				t.Fatal(r)
			}
			if r := p.g.call("GET", "/full/video/"+id+"/playinfo", nil, 200); r["playUrl"] != "http://127.0.0.1:16888/cloudpier-content/"+id {
				t.Fatal(r)
			}
		})
	}
}

func TestGalleryOversizeBeforeProvider(t *testing.T) {
	for _, n := range []int{9 << 20, 17 << 20} {
		g := newGalleryFixture(t)
		opts := Options{}
		if n > 16<<20 {
			f := FileStore{g.cfg.DataDir}
			opts.Stages = f
			opts.Journals = f
			opts.Provider = &uploadProbe{}
		}
		g.open(opts)
		e := g.call("POST", "/full/video", Row{"content": Row{"size": n}}, 413)
		if e["description"] != "GALLERY_STREAMING_REQUIRED" || g.reads != 0 {
			t.Fatal(e, g.reads)
		}
	}
}

func TestGalleryStreamRechecksEveryChunk(t *testing.T) {
	for _, fault := range []string{"switch", "native", "corrupt"} {
		t.Run(fault, func(t *testing.T) {
			p := newUploadProbe(t, 9<<20, false)
			p.fault = fault
			token, id, _ := p.stage()
			p.g.call("POST", "/full/video/"+id+"/storage", Row{"uploadId": token}, 503)
			if p.cleanups != 1 || p.g.writes != 0 || p.g.service.HasUpload(token) {
				t.Fatal("publication leaked")
			}
			if fault != "corrupt" && len(p.chunks) != 1 {
				t.Fatalf("continued after revocation: %v", p.chunks)
			}
			if fault == "corrupt" {
				if entries, e := os.ReadDir(filepath.Join(p.store.Dir, "stream-journals")); e != nil || len(entries) != 1 {
					t.Fatal("missing unverified recovery journal")
				}
			}
		})
	}
}

func TestGalleryStageExpiryShutdownAndFailure(t *testing.T) {
	for _, action := range []string{"shutdown", "expiry", "bad-receipt", "stale-lease", "killed", "duplicate-json"} {
		t.Run(action, func(t *testing.T) {
			p := newUploadProbe(t, 9<<20, false)
			token, id, _ := p.stage()
			s := p.g.service
			switch action {
			case "shutdown":
				if err := s.Shutdown(); err != nil {
					t.Fatal(err)
				}
			case "expiry":
				p.g.now = p.g.now.Add(5 * time.Minute)
				s.ExpireUploads()
			case "bad-receipt":
				p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token, "commit_meta": Row{"size": 10}}, 409)
			case "killed":
				if err := os.Symlink("missing", filepath.Join(p.store.Dir, "gallery-steady.disabled")); err != nil {
					t.Fatal(err)
				}
				p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token}, 503)
			case "duplicate-json":
				p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token, "commit_meta": `{"sha1":"bad","sha\u0031":"bad"}`}, 400)
			case "stale-lease":
				p.g.now = p.g.now.Add(91 * time.Second)
				p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token}, 503)
			}
			if p.cleanups != 1 || s.HasUpload(token) || p.begins != 0 {
				t.Fatal("stage not released")
			}
		})
	}
}

func TestGalleryIntentAndStateReconciliation(t *testing.T) {
	for _, fault := range []string{"lost", "stat", "state"} {
		t.Run(fault, func(t *testing.T) {
			p := newUploadProbe(t, 100, false)
			p.fault = fault
			token, id, _ := p.stage()
			p.g.fail = fault == "state"
			p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token}, 503)
			if p.g.service.intentIs("") || p.g.service.HasUpload(token) || p.g.writes != 0 {
				t.Fatal("uncertain write not held")
			}
			if fault == "state" {
				// A registered retry reaches the store again. A failed
				// write may have advanced the head, so keep its charge.
				events := len(p.g.service.policy.events)
				p.start(503)
				if len(p.g.service.policy.events) != events+1 {
					t.Fatal("ambiguous ledger write refunded")
				}
			}
			p.g.fail = false
			p.fault = ""
			if fault == "state" {
				if r := p.start(200); r["fileExists"] != true || !p.g.service.intentIs("") {
					t.Fatal(r)
				}
			} else {
				p.start(503)
			}
			if p.put != 1 {
				t.Fatal("replayed an uncertain upload")
			}
		})
	}
}

func TestBootRootReplacementAndPublicView(t *testing.T) {
	p := newUploadProbe(t, 64, false)
	s := p.g.service
	if s.RolloutView()["mode"] != "steady" {
		t.Fatal("missing steady view")
	}
	path := filepath.Join(p.store.Dir, "gallery-steady-root.json")
	if err := os.WriteFile(path, []byte(`{"driveId":"other","folderId":"other"}`), 0600); err != nil {
		t.Fatal(err)
	}
	p.start(503)
	if err := os.WriteFile(path, []byte(lookupRootJSON), 0600); err != nil {
		t.Fatal(err)
	}
	p.start(503)
	if p.lists != 0 || s.RolloutView()["mode"] != "off" {
		t.Fatal("restored pin re-enabled revoked service")
	}
}

func TestGalleryUploadSinglePUTAndCancel(t *testing.T) {
	p := newUploadProbe(t, 9<<20, false)
	s := p.g.service
	token := text(p.start(200)["uploadId"])
	input, w := io.Pipe()
	defer w.Close()
	done := make(chan error, 1)
	go func() {
		_, e := s.AcceptUploadStream(t.Context(), token, p.pin.Size, input)
		done <- e
	}()
	if _, e := w.Write([]byte("started")); e != nil {
		t.Fatal(e)
	}
	if _, e := s.AcceptUploadStream(t.Context(), token, p.pin.Size, bytes.NewReader(p.data)); e == nil {
		t.Fatal("reused ticket")
	}
	if e := s.Shutdown(); e != nil {
		t.Fatal(e)
	}
	select {
	case e := <-done:
		if e == nil {
			t.Fatal("short body accepted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked PUT not canceled")
	}
	streamEmpty(t, p.store, "staging")
}

func TestGalleryPUTRejectsSizeAndDigest(t *testing.T) {
	for _, fault := range []string{"size", "long", "short", "hash", "revoked"} {
		t.Run(fault, func(t *testing.T) {
			p := newUploadProbe(t, 12, false)
			token := text(p.start(200)["uploadId"])
			data := bytes.Clone(p.data)
			length := p.pin.Size
			switch fault {
			case "size":
				length++
			case "long":
				data = append(data, 1)
			case "short":
				data = data[:len(data)-1]
			case "hash":
				data[0] ^= 1
			case "revoked":
				p.g.native[0].Attributes = 0
			}
			if _, e := p.g.service.AcceptUploadStream(t.Context(), token, length, bytes.NewReader(data)); e == nil || p.g.service.HasUpload(token) || p.put != 0 {
				t.Fatal("invalid PUT or retained session")
			}
		})
	}
}

func assertUploadToken(t *testing.T, out Row) {
	t.Helper()
	token := text(out["uploadId"])
	if out["upload_id"] != token || object(out["kss"])["uploadId"] != token || object(out["storage"])["upload_id"] != token {
		t.Fatal("ticket aliases disagree")
	}
	for _, pattern := range []string{`^upl_[0-9a-f]{24}$`, `^upl_[a-f0-9]{24}$`} {
		if !regexp.MustCompile(pattern).MatchString(token) {
			t.Fatal("ticket rejected by Android format")
		}
	}
}

func TestUploadAndroidContract(t *testing.T) {
	for _, name := range []string{"GalleryWire", "GalleryHooks", "GalleryPilotAlbum", "TransferGuard"} {
		raw, err := os.ReadFile(filepath.Join("../../../android/src/io/github/huali/micloud2onedrive", name+".java"))
		pattern := `upl_[a-f0-9]{24}`
		if name == "TransferGuard" {
			pattern = `upl_[0-9a-f]{24}`
		}
		if err != nil || !bytes.Contains(raw, []byte(`.matches("`+pattern+`")`)) {
			t.Fatal("Android ticket contract changed")
		}
	}
	newUploadProbe(t, 64, false).start(200)
}

func TestGalleryAdmissionDiagnostics(t *testing.T) {
	p := newUploadProbe(t, 64, false)
	s := p.g.service
	s.policy.cfg.MaxItemsPerMinute = 1
	s.policy.cfg.MaxBytesPerDay = p.pin.Size
	p.folder.ChildCount = 1
	if p.start(503)["description"] != "GALLERY_LOOKUP_REJECTED" {
		t.Fatal("lookup failure not classified")
	}
	p.folder.ChildCount = 0
	if err := p.store.Write(strings.Repeat("a", 64)); err != nil {
		t.Fatal("intent setup failed")
	}
	if p.start(503)["description"] != reasonIntentHeld || s.Readiness().Reason != reasonIntentHeld || s.Reinit().Reason != reasonIntentHeld || s.intentIs("") {
		t.Fatal("intent not retained")
	}
	if len(s.policy.events) != 0 || s.policy.bytes != 0 || len(s.pending) != 0 {
		t.Fatal("pre-ticket rejection charged budget")
	}
}

func TestGalleryPendingLimit(t *testing.T) {
	p := newUploadProbe(t, 64, false)
	s := p.g.service
	s.policy.cfg.MaxItemsPerMinute = 16
	for i := 0; i < 8; i++ {
		p.pin.Name = fmt.Sprintf("%d.mp4", i)
		p.pin.SHA1 = fmt.Sprintf("%040x", i+1)
		p.start(200)
	}
	p.pin.Name = "next.mp4"
	p.pin.SHA1 = strings.Repeat("e", 40)
	if s.Readiness().Reason != reasonPendingFull || p.start(503)["description"] != reasonPendingFull || len(s.policy.events) != 8 || len(s.pending) != 8 {
		t.Fatal("pending capacity not enforced")
	}
}

func TestGalleryHistoricalClaimsFailure(t *testing.T) {
	p := newUploadProbe(t, 64, false)
	item := p.g.putItem("45", "11", 1, "custom")
	item["sha1"] = strings.Repeat("b", 40)
	item["fileName"] = "e\u0301"
	s := p.g.service
	if s.Load(t.Context()) != nil || s.claimsErr == nil || s.Readiness().Reason != reasonClaimsInvalid || p.start(503)["description"] != reasonClaimsInvalid || p.lists != 0 {
		t.Fatal("invalid historical row not diagnosed")
	}
}

// Simulate a provider that returns only QuickXor on list/stat and can
// independently read back the exact bytes of each newly created object.
type xorGallery struct {
	*uploadProbe
	items  []provider.Item
	bodies map[string][]byte
}

func (x *xorGallery) ResolveFolder(ctx context.Context, q provider.FolderRequest) (provider.Item, *provider.Error) {
	r, e := x.uploadProbe.ResolveFolder(ctx, q)
	r.ChildCount = len(x.items)
	return r, e
}
func (x *xorGallery) ListPage(ctx context.Context, o provider.ListOptions) (provider.ListResult, *provider.Error) {
	r, e := x.uploadProbe.ListPage(ctx, o)
	r.Items = slices.Clone(x.items)
	return r, e
}
func (x *xorGallery) StatByID(ctx context.Context, id string) (provider.Item, *provider.Error) {
	for _, r := range x.items {
		if r.ItemID == id {
			return r, nil
		}
	}
	return x.uploadProbe.StatByID(ctx, id)
}
func (x *xorGallery) PutSafe(_ context.Context, q provider.PutSafeRequest) (provider.Item, *provider.Error) {
	r := x.row
	r.Name = q.Name
	r.ItemID = fmt.Sprint(len(x.items) + 1)
	r.Path = q.TargetPath + "/" + q.Name
	r.SHA1 = ""
	r.QuickXor = "only"
	x.items = append(x.items, r)
	x.bodies[r.ItemID] = bytes.Clone(q.Data)
	r.SHA1 = q.SHA1
	r.SHA1Source = "input"
	return r, nil
}
func (x *xorGallery) OpenContent(_ context.Context, id, span string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	if x.bodies[id] == nil || span != "" {
		x.t.Fatal("unexpected readback")
	}
	x.reads++
	return io.NopCloser(bytes.NewReader(x.bodies[id])), 200, nil, nil
}
func TestGalleryQuickXorSequentialUploads(t *testing.T) {
	p := newUploadProbe(t, 128, false)
	x := &xorGallery{uploadProbe: p, bodies: map[string][]byte{}}
	p.g.open(Options{Provider: x, Intents: p.store})
	for i := 0; i < 2; i++ {
		p.pin.Name = fmt.Sprintf("%d.mp4", i)
		p.data[0] = byte(i)
		p.pin.SHA1 = fmt.Sprintf("%x", sha1.Sum(p.data))
		token, id, _ := p.stage()
		p.g.call("POST", "/full/video/"+id+"/storage", Row{"uploadId": token}, 200)
		if p.start(200)["fileExists"] != true {
			t.Fatal("durable receipt not recovered")
		}
	}
	if len(x.items) != 2 || x.reads != 2 || p.g.writes != 2 {
		t.Fatal("readback or publication count mismatch")
	}
	original := x.items[1]
	for _, change := range []func(*provider.Item){func(r *provider.Item) { r.ETag = "other" }, func(r *provider.Item) { r.CTag = "other" }, func(r *provider.Item) { r.Size++ }, func(r *provider.Item) { r.ParentID = "other" }, func(r *provider.Item) { r.SHA1 = strings.Repeat("a", 40) }} {
		x.items[1] = original
		change(&x.items[1])
		p.start(503)
	}
}

func TestGalleryAlbumUnbound(t *testing.T) {
	p := newUploadProbe(t, 64, false)
	p.g.native[0].Attributes = 17
	if p.start(503)["description"] != reasonAlbumUnbound || p.lists != 0 {
		t.Fatal("unauthorized album not classified")
	}
}

func TestGalleryReleaseProvisionalOnly(t *testing.T) {
	p := newUploadProbe(t, 64, false).g.service.policy
	a, err := p.reserve(64)
	if err != nil {
		t.Fatal("admission failed")
	}
	p.Release(a)
	b, err := p.reserve(64)
	if err != nil {
		t.Fatal("second admission failed")
	}
	p.Release(a)
	p.Release(admission{size: 65, serial: b.serial, at: b.at})
	if p.bytes != 64 || len(p.events) != 1 {
		t.Fatal("invalid refund affected newer ticket")
	}
	p.Release(b)
	p.Release(b)
	if p.bytes != 0 || len(p.events) != 0 {
		t.Fatal("release bounds failed")
	}
}

type observedIntents struct {
	FileStore
	written   chan struct{}
	sampled   chan struct{}
	sampling  atomic.Bool
	lockReads atomic.Int32
}

func (i *observedIntents) Write(key string) error {
	if err := i.FileStore.Write(key); err != nil {
		return err
	}
	// Guarantee a status sample while the publisher owns the intent.
	i.sampling.Store(true)
	close(i.written)
	<-i.sampled
	i.sampling.Store(false)
	return nil
}

func (i *observedIntents) Read() (string, error) {
	if i.sampling.Load() {
		i.lockReads.Add(1)
	}
	return i.FileStore.Read()
}

func TestReadinessDoesNotContendWithPublication(t *testing.T) {
	p := newUploadProbe(t, 64, false)
	s := p.g.service
	intents := &observedIntents{FileStore: p.store, written: make(chan struct{}), sampled: make(chan struct{})}
	s.opt.Intents = intents
	token, id, _ := p.stage()
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-done:
			return
		case <-intents.written:
		}
		if r := s.Readiness(); r.Reason != reasonIntentHeld {
			t.Error("missed active intent", r)
		}
		close(intents.sampled)
		for {
			select {
			case <-done:
				return
			default:
				s.Readiness()
			}
		}
	}()
	func() {
		defer func() { close(done); <-stopped }()
		p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token}, 200)
	}()
	if intents.lockReads.Load() != 0 || p.put != 1 || p.g.writes != 1 || !s.intentIs("") || s.Readiness().Reason != "" {
		t.Fatal("readiness interfered with publication", intents.lockReads.Load(), p.put, p.g.writes)
	}
}

func TestQuickXorTombstoneReceiptOnlyProvesAbsence(t *testing.T) {
	p := newUploadProbe(t, 128, false)
	x := &xorGallery{uploadProbe: p, bodies: map[string][]byte{}}
	p.g.open(Options{Provider: x, Intents: p.store})
	token, id, _ := p.stage()
	p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token}, 200)
	p.g.call("POST", "/full/"+id+"/delete", nil, 200)
	p.start(503) // neither a live hit nor permission to recreate
	old := p.pin
	p.pin.Name = "different.mp4"
	p.data[0] ^= 1
	p.pin.SHA1 = fmt.Sprintf("%x", sha1.Sum(p.data))
	original := x.items[0]
	x.items[0].ETag = "changed"
	x.items[0].QuickXor = old.SHA1
	p.start(503)
	x.items[0] = original
	token, next, _ := p.stage()
	p.g.call("POST", "/full/"+next+"/storage", Row{"uploadId": token}, 200)
	p.g.call("POST", "/full/batchpurge", Row{"ids": id}, 200)
	p.pin = old
	p.start(503)
	p.pin.Name = "third.mp4"
	p.data[0] ^= 2
	p.pin.SHA1 = fmt.Sprintf("%x", sha1.Sum(p.data))
	p.start(200)
	if len(x.items) != 2 || x.reads != 2 {
		t.Fatal("unexpected writes or reads", x.items, x.reads)
	}
}

func TestRegisteredHitLocalMismatchRefundsBudget(t *testing.T) {
	p := newUploadProbe(t, 64, false)
	token, id, _ := p.stage()
	p.g.call("POST", "/full/"+id+"/storage", Row{"uploadId": token}, 200)
	policy := p.g.service.policy
	before, count, stats := policy.bytes, len(policy.events), p.stats
	// The exact registered video is not a valid image registration.
	p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": p.pin.Name, "size": p.pin.Size, "sha1": p.pin.SHA1}}, 503)
	if p.stats != stats+1 || policy.bytes != before || len(policy.events) != count || p.g.writes != 1 {
		t.Fatal("pre-write mismatch consumed budget", p.stats, policy.bytes, len(policy.events))
	}
	if p.start(200)["fileExists"] != true || len(policy.events) != count+1 {
		t.Fatal("successful ACK not charged")
	}
}
