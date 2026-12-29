package sfs

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
	"github.com/huali/m2od/internal/provider"
)

type blobs struct {
	ready, dedup bool
	n            int
}

var blob = Blob{FileID: "fid_fixture", SHA1: "abc", Size: 4}

func (b *blobs) CreateUploadSession(ctx context.Context, p Upload) (Session, error) {
	b.n++
	return Session{UploadID: state.Text(b.n), Deduplicated: b.dedup, Blob: blob}, nil
}

func (b *blobs) CommitUpload(ctx context.Context, id string, meta any, scope string) (Blob, error) {
	if !b.ready || scope != "sfs:recorder" {
		return Blob{}, errors.New("not ready")
	}
	return blob, nil
}

func (b *blobs) GetFile(context.Context, string) (Blob, error) { return blob, nil }

const base = "/mic/sfs/v2/user/ns/recorder"

func TestRecorder(t *testing.T) {
	s := &statetest.Store{}
	b := &blobs{}
	h := &Handler{Store: s, Blobs: b}
	call := func(method, path string, p obj, code int) obj {
		return state.Map(statetest.Call(t, h, method, base+path, p, code)["data"])
	}
	input := obj{"data": `{"size":4,"sha1":"ABC","fileName":"fixture"}`}
	first := call("POST", "/file/storage", input, 200)
	second := call("POST", "/file", input, 200)
	id := first["fileId"].(string)
	if first["info"] != nil || id == second["fileId"] || state.Map(first["kss"])["uploadUrl"] != "http://127.0.0.1/kss/upload/1" {
		t.Fatal("upload reservation")
	}
	receipt := obj{"data": `{"kss":{"file_meta":"1","commit_metas":["fixture"]}}`}
	path := "/file/" + id + "/storage"
	call("POST", path, receipt, 409)
	b.ready = true
	call("POST", "/file/other/storage", receipt, 409)
	call("POST", "/file/storage", state.Merge(receipt, obj{"upload_id": "2"}), 409)
	statetest.Call(t, h, "POST", "/mic/sfs/v2/user/ns/other/file/storage", receipt, 409)
	s.FailWrite = true
	call("POST", path, receipt, 503)
	s.FailWrite = false
	info := state.Map(call("POST", path, receipt, 200)["info"])
	if info["id"] != id || info["modify_time"].(int64) <= 0 || state.Has(info, "_blobFileId") {
		t.Fatal("format")
	}
	call("POST", path, receipt, 409)
	call("POST", "/file/storage", obj{"uploadId": "2"}, 200)
	if state.Map(call("GET", path, nil, 200)["kss"])["downloadUrl"] != "http://127.0.0.1/kss/download/fid_fixture" {
		t.Fatal("download")
	}
	if call("GET", "/quota", nil, 200)["available"] != int64(750) {
		t.Fatal("quota")
	}
	b.dedup = true
	dup := call("POST", "/file", obj{"modify_time": "12.9"}, 200)
	if dup["existed"] != true || state.Map(dup["info"])["modify_time"] != int64(12) {
		t.Fatal("dedup")
	}
	page := call("GET", "/custom", obj{"limit": 1}, 200)
	if page["hasMore"] != true || page["syncTag"] != "1" || page["ts"] == nil {
		t.Fatal("cursor")
	}
	tail := call("GET", "/dir/0/list", obj{"syncTag": page["syncTag"]}, 200)
	if len(tail["list"].([]obj)) != 2 {
		t.Fatal("tail")
	}
	call("POST", "/file/"+id+"/delete", nil, 200)
	removed := call("POST", "/file/batchdelete", obj{"ids": `["200002","missing"]`}, 200)
	if len(removed["deleted"].([]any)) != 1 {
		t.Fatal("batch")
	}
	for path, n := range map[string]int{"/": 3, "/file": 3, "/custom": 1, "/removed": 2} {
		rows := call("GET", path, nil, 200)["files"].([]obj)
		if len(rows) != n {
			t.Fatal(path)
		}
		for _, row := range rows {
			if row["modify_time"].(int64) < 0 || state.Has(row, "_blobFileId") {
				t.Fatal("bad row")
			}
		}
	}
	for _, path := range []string{"/id/1/move", "/batchMove"} {
		call("POST", path, nil, 501)
	}
	statetest.Call(t, h, "GET", "/mic/sfs/v2/user/ns/../custom", nil, 400)
	statetest.Call(t, h, "GET", "/mic/file/v2/user/full", nil, 200)
	statetest.Call(t, h, "POST", "/mic/file/v2/user/full", nil, 501)
}

func TestDraftIDCollisions(t *testing.T) {
	s := &statetest.Store{}
	b := &blobs{ready: true}
	h := &Handler{Store: s, Blobs: b}
	req := obj{"id": "200002", "name": "draft"}
	statetest.Call(t, h, "POST", base+"/file", req, 200)
	statetest.Call(t, h, "POST", base+"/file", req, 409)
	if b.n != 1 {
		t.Fatal("session allocated on collision")
	}
	auto := state.Map(statetest.Call(t, h, "POST", base+"/file", nil, 200)["data"])
	if auto["fileId"] != "200003" {
		t.Fatal(auto)
	}

	// Publish through a second handler between reservation and commit.
	other := &Handler{Store: s, Blobs: &blobs{dedup: true}}
	statetest.Call(t, other, "POST", base+"/file", obj{"id": "200002", "name": "saved", "_commitId": "1"}, 200)
	if got := statetest.Call(t, h, "POST", base+"/file/storage", obj{"uploadId": "1"}, 409); got["description"] != "SFS_ID_CONFLICT" {
		t.Fatal("unrelated record not treated as collision", got)
	}
	statetest.Call(t, other, "POST", base+"/file", req, 409)
	if s.Writes != 1 {
		t.Fatal("existing record overwritten")
	}
}

type ticketStore struct{ *statetest.Store }

func (*ticketStore) OpenBlob(context.Context, string) (io.ReadCloser, error) {
	panic("unexpected read")
}
func (*ticketStore) PutBlob(context.Context, string, ledger.BlobInfo, io.Reader) error {
	panic("unexpected write")
}

type ticketAdapter struct {
	blobs
	engine *ledger.BlobEngine
}

func (b *ticketAdapter) CreateUploadSession(ctx context.Context, p Upload) (Session, error) {
	s, err := b.engine.CreateUploadSession(ctx, ledger.UploadRequest{Binding: ledger.Binding{Scope: p.Scope}})
	return Session{UploadID: s.UploadID}, err
}

func TestGoneTicketReleasesDraft(t *testing.T) {
	s := &ticketStore{&statetest.Store{}}
	engine := ledger.NewBlobEngine(s, t.TempDir())
	h := &Handler{Store: s, Blobs: &ticketAdapter{engine: engine}}
	req := obj{"id": "mine"}
	first := state.Map(statetest.Call(t, h, "POST", base+"/file", req, 200)["data"])
	id := first["uploadId"].(string)
	statetest.Call(t, h, "POST", base+"/file", req, 409)
	if !engine.CancelUpload(id) {
		t.Fatal("ticket missing")
	}
	statetest.Call(t, h, "POST", base+"/file", req, 200)
	statetest.Call(t, h, "POST", base+"/file/storage", obj{"uploadId": id}, 409)
	space, _ := h.spaces.Load("recorder")
	if len(space.(*namespace).pending) != 1 {
		t.Fatal("stale draft retained")
	}
}

func TestLegacyModifyTime(t *testing.T) {
	for _, v := range []any{nil, "not-a-number", -1, 1.9} {
		row := format(obj{"modify_time": v, "dateModified": 100})
		n, ok := row["modify_time"].(int64)
		if !ok || n < 0 || v == nil && n != 100 {
			t.Fatal("not a long")
		}
	}
}

type lostSave struct{ *statetest.Store }

func (s lostSave) PutJSONAtomic(ctx context.Context, path string, doc any) *provider.Error {
	if e := s.Store.PutJSONAtomic(ctx, path, doc); e != nil {
		return e
	}
	return &provider.Error{Status: 503}
}

func TestAmbiguousCommitAcknowledgedOnce(t *testing.T) {
	s := lostSave{&statetest.Store{}}
	b := &blobs{ready: true}
	h := &Handler{Store: s, Blobs: b}
	start := state.Map(statetest.Call(t, h, "POST", base+"/file", nil, 200)["data"])
	path := base + "/file/" + state.Text(start["fileId"]) + "/storage"
	req := obj{"uploadId": start["uploadId"]}
	statetest.Call(t, h, "POST", path, req, 503)
	b.ready = false
	before := string(s.Docs["sfs/recorder/state.json"])
	statetest.Call(t, h, "POST", path, obj{"uploadId": start["uploadId"], "upload_id": "other"}, 409)
	out := state.Map(statetest.Call(t, h, "POST", path, req, 200)["data"])
	info := state.Map(out["info"])
	if state.Has(info, "_commitId") || state.Int(info["tag"]) != 1 || out["fileId"] != start["fileId"] ||
		s.Writes != 1 || string(s.Docs["sfs/recorder/state.json"]) != before {
		t.Fatal("commit duplicated or private identity leaked", out)
	}
	statetest.Call(t, h, "POST", path, req, 409)
}
