package gallery

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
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
	return "local-preview", nil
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
			"23": Row{"small": "private-preview"},
			"25": Row{"large": "big", "small": "tiny", "1024": "exact"},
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
	return object(r.Body["data"])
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
	if out["thumbnailId"] != "local-preview" || object(out["content"])["smallStatus"] != "custom" || f.blobs != 1 || f.writes != 1 ||
		object(object(f.state["thumbnails"])["21"])["120"] != "local-preview" || number(f.state["tagCounter"]) != 9 {
		t.Fatal("invalid commit result", out)
	}
	info := f.request("GET", "/full/21/thumbnail/info", Row{"resolution": 120}, 200)
	if info["url"] != thumbOrigin+"/kss/download/local-preview" || info["largeStatus"] != "temp" || info["smallSizeInfo"] != nil {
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
	if len(content) != 2 || object(content["25"])["data"] != thumbOrigin+"/kss/download/big" || object(content["21"])["isUrl"] != true {
		t.Fatal(content)
	}
	list = f.request("POST", "/thumbnails", Row{"data": Row{"ids": []string{"25"}, "resolution": "1024"}}, 200)
	if object(object(list["content"])["25"])["data"] != thumbOrigin+"/kss/download/exact" {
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
