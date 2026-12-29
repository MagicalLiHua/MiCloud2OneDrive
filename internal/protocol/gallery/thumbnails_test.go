package gallery

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
)

const thumbOrigin = "http://127.0.0.1:16888"
const thumbData = "small JPEG"

type thumbFixture struct {
	t             *testing.T
	s             *Service
	state         Row
	attrs         int64
	writes, blobs int
}

func (f *thumbFixture) Read(context.Context) (Row, error) { return f.state, nil }
func (f *thumbFixture) Write(_ context.Context, state Row, delta []Row, guard func() error) error {
	if err := guard(); err != nil {
		return err
	}
	if len(delta) != 2 || delta[0]["op"] != "upsertItem" || delta[0]["id"] != "21" || delta[0]["thumbnails"] == nil || delta[1]["op"] != "setCounters" {
		f.t.Fatal("thumbnail receipt missing from delta")
	}
	f.state = state
	f.writes++
	return nil
}
func (f *thumbFixture) ReadAlbums() ([]NativeAlbum, error) {
	return []NativeAlbum{{ServerID: "101", Name: "Camera", LocalPath: "DCIM/Camera", Attributes: f.attrs}}, nil
}
func (f *thumbFixture) storeBlob(_ context.Context, id, res string, data []byte, sha, md string) (string, error) {
	if id != "21" || res != "120" || string(data) != thumbData || sha != fmt.Sprintf("%x", sha1.Sum(data)) || md != fmt.Sprintf("%x", md5.Sum(data)) {
		f.t.Fatalf("thumbnail not bound to verified bytes: %s %s %s %s", id, res, sha, md)
	}
	f.blobs++
	return "fid_111111111111111111111111", nil
}
func newThumbFixture(t *testing.T) *thumbFixture {
	f := &thumbFixture{t: t, attrs: 1}
	f.state = Row{"idCounter": 100001, "tagCounter": 9, "setting": Row{},
		"albums": Row{
			"101": Row{"id": "101", "groupId": "101", "status": "custom", "fileName": "Camera", "description": Row{"localFile": "DCIM/Camera"}},
			"102": Row{"id": "102", "status": "custom", "isHidden": true, "fileName": "Private"},
		},
		"items": Row{
			"21": Row{"id": "21", "groupId": "101", "type": "video", "status": "custom", "tag": 9, "_cloudpierItemId": "remote"},
			"22": Row{"id": "22", "groupId": "101", "status": "custom", "_fileId": "local-original"},
			"23": Row{"id": "23", "groupId": "102", "status": "custom", "_cloudpierItemId": "secret"},
			"24": Row{"id": "24", "groupId": "101", "status": "deleted", "_cloudpierItemId": "deleted"},
			"25": Row{"id": "25", "groupId": "101", "status": "custom", "_fileId": "video-original"},
		},
		"thumbnails": Row{
			"23": Row{"small": "fid_222222222222222222222222"},
			"25": Row{"large": "fid_333333333333333333333333", "small": "fid_444444444444444444444444", "1024": "fid_555555555555555555555555"},
		},
	}
	cfg := config.Default(t.TempDir())
	cfg.Gallery.Mode = "steady"
	cfg.Gallery.MaxItemsPerMinute = 1
	s, err := NewService(Options{Config: cfg, Store: f, AlbumReader: f, StoreThumbnail: f.storeBlob})
	if err != nil {
		t.Fatal(err)
	}
	f.s = s
	t.Cleanup(func() { _ = s.Shutdown() })
	return f
}

func (f *thumbFixture) request(method, path string, p Row, want int) Row {
	f.t.Helper()
	r, handled := f.s.Handle(f.t.Context(), method, prefix+"/user"+path, p, thumbOrigin+"/")
	if !handled || r.StatusCode != want {
		f.t.Fatalf("%s %s want %d; got %+v", method, path, want, r)
	}
	out := object(r.Body["data"])
	if want == 200 && strings.HasSuffix(path, "/create/thumbnail") {
		assertUploadToken(f.t, out)
	}
	return out
}

func TestThumbnailSFSCreateUploadCommit(t *testing.T) {
	f := newThumbFixture(t)
	sha := fmt.Sprintf("%x", sha1.Sum([]byte(thumbData)))
	meta := Row{"resolution": 120, "sha1": sha, "size": len(thumbData)}
	batch, _ := json.Marshal([]Row{{"requestThumbMeta": meta}})
	start := f.request("POST", "/full/21/create/thumbnail", Row{"thumbnailInfos": string(batch)}, 200)
	token := text(start["uploadId"])
	kss := object(start["kss"])
	slot := object(kss["small"])
	local := object(slot["kss"])
	if token == "" || start["fileExists"] != false || local["stat"] != "OK" || slot["meta"] != token ||
		object(local["small"])["meta"] != token || kss["contentCacheKey"] != token {
		t.Fatalf("incomplete SFS descriptor: %+v", start)
	}
	// A full rate window blocks new tickets, but never the admitted commit.
	f.request("POST", "/full/21/create/thumbnail", meta, 503)
	receipt, err := f.s.AcceptUploadStream(t.Context(), token, int64(len(thumbData)), bytes.NewBufferString(thumbData))
	if err != nil {
		t.Fatal(err)
	}
	nested := Row{"meta": token, "commit_meta": receipt.CommitMeta}
	commit, _ := json.Marshal([]Row{{"uploadId": token, "kssCommit": nested}})
	out := f.request("POST", "/full/21/commit/thumbnail", Row{"commitMetas": string(commit)}, 200)
	if out["thumbnailId"] != "fid_111111111111111111111111" || object(out["content"])["smallStatus"] != "custom" || f.blobs != 1 || f.writes != 1 ||
		object(object(f.state["thumbnails"])["21"])["120"] != "fid_111111111111111111111111" || number(f.state["tagCounter"]) != 9 {
		t.Fatal("invalid commit result", out)
	}
	info := f.request("GET", "/full/21/thumbnail/info", Row{"resolution": 120}, 200)
	if info["url"] != thumbOrigin+"/kss/download/fid_111111111111111111111111" || info["largeStatus"] != "temp" || info["smallSizeInfo"] != nil {
		t.Fatal(info)
	}
}

func TestThumbnailReadsIsolateHiddenAndOriginals(t *testing.T) {
	f := newThumbFixture(t)
	info := f.request("GET", "/full/21/thumbnail/info", nil, 200)
	if info["smallStatus"] != "temp" || info["largeStatus"] != "temp" || info["url"] != thumbOrigin+"/cloudpier-thumb/21" ||
		object(info["largeSizeInfo"])["width"] != 1280 {
		t.Fatal("proxy counted as a receipt", info)
	}
	f.request("GET", "/full/23/thumbnail/info", nil, 404)
	f.request("GET", "/full/21/thumbnail/failure", nil, 501)
	list := f.request("GET", "/thumbnails", Row{"ids": "21, 22,23,24,25", "width": "1920"}, 200)
	content := object(list["content"])
	if len(content) != 2 || object(content["25"])["data"] != thumbOrigin+"/kss/download/fid_333333333333333333333333" || object(content["21"])["isUrl"] != true {
		t.Fatal(content)
	}
	list = f.request("POST", "/thumbnails", Row{"data": Row{"ids": []string{"25"}, "resolution": "1024"}}, 200)
	if object(object(list["content"])["25"])["data"] != thumbOrigin+"/kss/download/fid_555555555555555555555555" {
		t.Fatal(list)
	}
	for _, ids := range []any{"", []string{"21", "21"}, "21,bad", strings.Repeat("21,", 201)} {
		f.request("POST", "/thumbnails", Row{"ids": ids}, 400)
	}
	if f.writes != 0 || f.blobs != 0 {
		t.Fatal("read mutated state")
	}
}

func TestThumbnailAmbiguousOrInvalidInputs(t *testing.T) {
	f := newThumbFixture(t)
	path := "/full/21/create/thumbnail"
	sha := strings.Repeat("a", 40)
	meta := Row{"sha1": sha, "size": 4, "resolution": "small"}
	for _, p := range []Row{
		{"sha1": sha, "size": "4e0"}, {"sha1": sha, "size": 4, "resolution": []int{120}}, {"itemId": "22", "content": meta},
		{"size": 1, "thumbnailInfos": []Row{{"requestThumbMeta": meta}}},
		{"thumbnailInfos": []Row{{"requestThumbMeta": meta}, {"requestThumbMeta": meta}}},
		{"thumbnailInfos": []Row{{"requestThumbMeta": `{"size":2,"s\u0069ze":2}`}}},
	} {
		f.request("POST", path, p, 400)
	}
	f.request("POST", path, Row{"size": (8 << 20) + 1, "sha1": sha}, 413)
	f.request("POST", "/full/23/create/thumbnail", meta, 404)
	f.attrs = 17
	f.request("POST", path, meta, 503)
	if len(f.s.pending) != 0 || f.writes != 0 || f.blobs != 0 {
		t.Fatal("invalid request admitted")
	}
}

type testBlobs map[string]*ledger.BlobFile

func (b testBlobs) GetFile(_ context.Context, id string) (*ledger.BlobFile, error) { return b[id], nil }

func TestThumbnailIDAndMissingReceipt(t *testing.T) {
	f := newThumbFixture(t)
	const key = "fid_aaaaaaaaaaaaaaaaaaaaaaaa"
	for _, bad := range []string{"bad", key + "0", strings.ToUpper(key), key[1:]} {
		if thumbFile(bad) != "" {
			t.Fatal("invalid receipt accepted")
		}
	}
	object(f.state["thumbnails"])["21"] = Row{"small": key, "large": "invalid"}
	b := testBlobs{}
	f.s.opt.Blobs = b
	info := f.request("GET", "/full/21/thumbnail/info", nil, 200)
	if info["url"] != thumbOrigin+"/cloudpier-thumb/21" || info["smallStatus"] != "temp" || info["largeStatus"] != "temp" {
		t.Fatal("stale receipt advertised")
	}
	b[key] = &ledger.BlobFile{FileID: key, BlobInfo: ledger.BlobInfo{Size: 4, SHA1: strings.Repeat("a", 40), MD5: strings.Repeat("b", 32)}}
	if f.request("GET", "/full/21/thumbnail/info", nil, 200)["smallStatus"] != "custom" {
		t.Fatal("valid receipt not restored")
	}
}
func TestThumbnailUploadLimitAndToken(t *testing.T) {
	f := newThumbFixture(t)
	m := Row{"sha1": strings.Repeat("a", 40), "size": (2 << 20) + 1}
	f.request("POST", "/full/21/create/thumbnail", m, 413)
	m["size"] = 2 << 20
	f.request("POST", "/full/21/create/thumbnail", m, 200)
}

type previewIndex struct {
	testBlobs
	loads int
}

func (b *previewIndex) FileIndex(context.Context) (map[string]ledger.BlobFile, error) {
	b.loads++
	out := make(map[string]ledger.BlobFile)
	for key, blob := range b.testBlobs {
		out[key] = *blob
	}
	return out, nil
}

func (b *previewIndex) GetFile(context.Context, string) (*ledger.BlobFile, error) {
	panic("thumbnail request bypassed its index snapshot")
}

func (b *previewIndex) PreviewExists(_ context.Context, info ledger.BlobInfo) bool {
	return info.Size == int64(len(thumbData))
}

func TestThumbnailProjectionSharedAcrossResponses(t *testing.T) {
	f := newThumbFixture(t)
	const old = "fid_aaaaaaaaaaaaaaaaaaaaaaaa"
	const key = "fid_111111111111111111111111"
	sha := fmt.Sprintf("%x", sha1.Sum([]byte(thumbData)))
	md := fmt.Sprintf("%x", md5.Sum([]byte(thumbData)))
	index := &previewIndex{testBlobs: testBlobs{
		old: {FileID: old, BlobInfo: ledger.BlobInfo{Size: 4, SHA1: strings.Repeat("a", 40), MD5: strings.Repeat("b", 32)}},
		key: {FileID: key, BlobInfo: ledger.BlobInfo{Size: int64(len(thumbData)), SHA1: sha, MD5: md}},
	}}
	f.s.opt.Blobs = index
	object(f.state["thumbnails"])["21"] = Row{"large": old}
	object(f.state["thumbnails"])["22"] = Row{"large": old}
	object(object(f.state["items"])["22"])["tag"] = 8
	start := f.request("POST", "/full/21/create/thumbnail", Row{"resolution": 120, "sha1": sha, "size": len(thumbData)}, 200)
	token := text(start["uploadId"])
	if _, err := f.s.AcceptUploadStream(t.Context(), token, int64(len(thumbData)), bytes.NewBufferString(thumbData)); err != nil {
		t.Fatal(err)
	}
	commit := f.request("POST", "/full/21/commit/thumbnail", Row{"uploadId": token}, 200)
	info := f.request("GET", "/full/21/thumbnail/info", nil, 200)
	pull := array(f.request("GET", "/full", nil, 200)["content"])
	if len(pull) != 2 || index.loads != 3 {
		t.Fatal("one index per request required", index.loads, pull)
	}
	for _, status := range []Row{object(commit["content"]), info, object(object(pull[1])["thumbStatus"])} {
		if status["largeStatus"] != "temp" || status["smallStatus"] != "custom" {
			t.Fatal("stale preview projection", status)
		}
	}
	if object(object(pull[0])["thumbStatus"])["largeStatus"] != "temp" {
		t.Fatal("missing preview advertised")
	}
}

type blockingPreviews struct {
	*previewIndex
	started      chan int64
	release      chan struct{}
	active, peak atomic.Int32
}

func (b *blockingPreviews) PreviewExists(ctx context.Context, info ledger.BlobInfo) bool {
	n := b.active.Add(1)
	defer b.active.Add(-1)
	for old := b.peak.Load(); n > old && !b.peak.CompareAndSwap(old, n); old = b.peak.Load() {
	}
	b.started <- info.Size
	select {
	case <-ctx.Done():
		return false
	case <-b.release:
		return info.Size != 1
	}
}

func TestPullPreviewWorkersOutsideLock(t *testing.T) {
	testPreviewWorkers(t, "GET", "/user/full", nil)
}

func TestBatchThumbnailWorkersOutsideLock(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			testPreviewWorkers(t, method, "/user/thumbnails", Row{"ids": "31,32,33,34,35,36,37,38"})
		})
	}
}

func testPreviewWorkers(t *testing.T, method, path string, params Row) {
	g := newGalleryFixture(t)
	b := &blockingPreviews{previewIndex: &previewIndex{testBlobs: testBlobs{}}, started: make(chan int64, 32), release: make(chan struct{})}
	for i := 1; i <= 8; i++ {
		id := fmt.Sprint(30 + i)
		g.putItem(id, "11", i+2, "custom")
		key := fmt.Sprintf("fid_%024x", i)
		b.testBlobs[key] = &ledger.BlobFile{FileID: key, BlobInfo: ledger.BlobInfo{Size: int64(i), SHA1: fmt.Sprintf("%040x", i), MD5: fmt.Sprintf("%032x", i)}}
		object(g.state["thumbnails"])[id] = Row{"small": key, "large": "fid_000000000000000000000001"}
	}
	g.open(Options{Blobs: b})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan Response, 1)
	go func() {
		r, _ := g.service.Handle(ctx, method, prefix+path, params, thumbOrigin)
		done <- r
	}()
	seen := map[int64]int{}
	for range 4 {
		select {
		case id := <-b.started:
			seen[id]++
		case <-time.After(3 * time.Second):
			t.Fatal("preview probes serialized")
		}
	}
	if !g.service.mu.TryLock() {
		t.Fatal("writer lock held during remote probes")
	}
	g.service.mu.Unlock()
	close(b.release)
	r := <-done
	close(b.started)
	for id := range b.started {
		seen[id]++
	}
	if path == "/user/thumbnails" {
		content := object(object(r.Body["data"])["content"])
		if r.StatusCode != 200 || len(content) != 8 || b.peak.Load() != 4 || b.loads != 1 {
			t.Fatal(r, b.peak.Load(), b.loads)
		}
		for i := 1; i <= 8; i++ {
			id := fmt.Sprint(30 + i)
			want := fmt.Sprintf("%s/kss/download/fid_%024x", thumbOrigin, i)
			if i == 1 {
				want = thumbOrigin + "/cloudpier-thumb/" + id
			}
			if seen[int64(i)] != 1 || object(content[id])["url"] != want {
				t.Fatal(seen, content[id])
			}
		}
		return
	}
	rows := array(object(r.Body["data"])["content"])
	if r.StatusCode != 200 || len(rows) != 8 || b.peak.Load() != 4 || b.loads != 1 {
		t.Fatal(r, b.peak.Load(), b.loads)
	}
	for i, row := range rows {
		status := object(object(row)["thumbStatus"])
		if seen[int64(i+1)] != 1 || status["largeStatus"] != "temp" || (status["smallStatus"] == "custom") != (i != 0) {
			t.Fatal(seen, status)
		}
	}
}
