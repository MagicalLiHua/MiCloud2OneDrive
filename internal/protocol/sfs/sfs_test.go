package sfs

import (
	"context"
	"errors"
	"testing"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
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

func TestLegacyModifyTime(t *testing.T) {
	for _, v := range []any{nil, "not-a-number", -1, 1.9} {
		row := format(obj{"modify_time": v, "dateModified": 100})
		n, ok := row["modify_time"].(int64)
		if !ok || n < 0 || v == nil && n != 100 {
			t.Fatal("not a long")
		}
	}
}
