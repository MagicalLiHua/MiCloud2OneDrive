package notes

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
)

func data(b obj) obj { return state.Map(b["data"]) }

func TestNotes(t *testing.T) {
	s := &statetest.Store{}
	call := func(method, path string, p obj, code int) obj {
		return statetest.Call(t, &Handler{Store: s}, method, noteBase+path, p, code)
	}
	for _, path := range []string{"/upgrade", "/full/upgrade"} {
		d := data(call("GET", path, obj{"syncTag": "47"}, 200))
		if d["syncTag"] != "47" || d["syncExtraInfo"] != "" {
			t.Fatal(path)
		}
	}
	b := call("POST", "/full/batch", obj{"batchContent": `[{"path":"/folder","entry":{"subject":"sample"}},{"path":"/mic/note/v3/user/note","ckey":"n","params":{"ckey":"ignored","entry":{"extraInfo":{"a":1}}}}]`}, 200)
	list := data(b)["list"].([]obj)
	d := data(list[1])
	rec := state.Map(d["entry"])
	if list[1]["ckey"] != "n" || d["id"] != rec["id"] || d["tag"] != rec["tag"] || rec["tag"] != "2" || rec["extraInfo"] != `{"a":1}` {
		t.Fatal("envelope")
	}
	page := data(call("GET", "/full", obj{"limit": "1"}, 200))
	if page["lastPage"] != false || page["syncTag"] != "1" {
		t.Fatal("pagination")
	}
	edit := data(call("POST", "/note/300002", obj{"entry": `{"content":"sample","tag":"2"}`}, 200))
	stale := call("POST", "/full/300002/delete", obj{"tag": "2", "ckey": "d"}, 409)
	if stale["ckey"] != "d" || data(stale)["conflict"] != true || state.Map(stale["conflictEntry"])["tag"] != edit["tag"] || state.Map(data(stale)["conflictEntry"])["tag"] != edit["tag"] {
		t.Fatal("conflict")
	}
	call("POST", "/note/300002", obj{"tag": "2", "entry": obj{"tag": edit["tag"]}}, 409)
	call("POST", "/full/300002/delete", obj{"tag": edit["tag"]}, 200)
	call("POST", "/folder/300001", obj{"entity": obj{"subject": "new"}}, 200)
	call("POST", "/full/300001/delete", nil, 200)
	if state.Map(data(call("POST", "/folder/300001/restore", nil, 200))["entry"])["status"] != "normal" {
		t.Fatal("restore")
	}
	before := s.Writes
	for _, bad := range []any{nil, 3, "null", "[]", "{"} {
		call("POST", "/full/batch", obj{"batchContent": []obj{{"entry": obj{"content": "first"}}, {"entry": obj{"setting": bad}}}}, 400)
	}
	if s.Writes != before {
		t.Fatal("partial save")
	}
}

func TestTodo(t *testing.T) {
	h := &Handler{Store: &statetest.Store{}}
	call := func(method, path string, p obj, code int) obj {
		return data(statetest.Call(t, h, method, todoBase+"/records"+path, p, code))
	}
	if call("GET", "/0", nil, 200)["type"] != "sort" {
		t.Fatal("singleton")
	}
	for _, id := range []any{"0", "99999999", "9223372036854775808", "01", 1e18} {
		call("POST", "", obj{"record": obj{"id": id}}, 400)
	}
	a := call("POST", "", obj{"record": `{"type":"entity","contentJson":{"text":"fixture"}}`}, 200)
	id := a["id"].(string)
	if id != "100000001" || state.Map(state.Map(a["contentJson"])["entity"])["text"] != "fixture" {
		t.Fatal("allocation")
	}
	call("POST", "", obj{"entity": obj{"id": id}}, 409)
	update := call("POST", "/"+id+"/update", obj{"eTag": "1", "record": obj{"label": "changed"}}, 200)
	conflict := call("POST", "/"+id+"/delete", obj{"eTag": 1}, 409)
	if conflict["conflictType"] != "eTag" || state.Int(state.Map(conflict["conflictRecord"])["eTag"]) != state.Int(update["eTag"]) {
		t.Fatal("stale")
	}
	call("POST", "/"+id+"/delete", obj{"eTag": 2}, 200)
	call("POST", "/0/delete", nil, 400)
	call("POST", "/0/update", obj{"type": "entity"}, 400)
	sort := func(tag any, orders any, code int) obj {
		return call("POST", "/0/update", obj{"eTag": "0", "record": obj{"type": "sort", "contentJson": obj{"eTag": tag, "orders": orders}}}, code)
	}
	rev := sort(0, []int{100000001}, 200)["eTag"]
	sort(rev, []int{}, 200)
	sort(rev, []int{}, 409)
	sort(5, []string{"1"}, 400)
	call("POST", "", obj{"id": "9223372036854775807"}, 200)
	page := call("GET", "", obj{"limit": 1, "sync_etag": "0"}, 200)
	if page["hasMore"] != true || page["syncToken"] != "3" || page["watermark"] != int64(3) {
		t.Fatal("todo pagination")
	}
}

type blobs struct {
	blob         Blob
	payload      []byte
	dedup, ready bool
	scope        string
	reads        int
}

func (b *blobs) CreateUploadSession(ctx context.Context, p Upload) (Session, error) {
	b.scope = p.Scope
	return Session{UploadID: "session", Blob: b.blob, Deduplicated: b.dedup}, nil
}

func (b *blobs) CommitUpload(ctx context.Context, id string, meta any, scope string) (Blob, error) {
	if scope != b.scope || !b.ready {
		return Blob{}, errors.New("not ready")
	}
	return b.blob, nil
}

func (b *blobs) FindVerified(ctx context.Context, sha string, size int64) (Blob, error) {
	r, err := b.OpenUncached(ctx, b.blob)
	if err != nil {
		return Blob{}, err
	}
	defer r.Close()
	h := sha1.New()
	n, err := io.Copy(h, r)
	if err != nil || n != size || fmt.Sprintf("%x", h.Sum(nil)) != sha {
		return Blob{}, errors.New("blob mismatch")
	}
	return b.blob, nil
}

func (b *blobs) OpenUncached(context.Context, Blob) (io.ReadCloser, error) {
	b.reads++
	return io.NopCloser(bytes.NewReader(b.payload)), nil
}

func TestMediaProofSingleRead(t *testing.T) {
	payload := []byte("sample")
	hash := fmt.Sprintf("%x", sha1.Sum(payload))
	id := "fid_" + hash[:24]
	item := MediaItem{"note_img", hash, 6}
	for _, b := range []Blob{
		{FileID: id, SHA1: hash, Size: 6},
		{FileID: "other", SHA1: hash, Size: 6},
		{FileID: id, SHA1: strings.Repeat("0", 40), Size: 6},
		{FileID: id, SHA1: hash, Size: 7},
	} {
		store := &blobs{payload: payload, blob: b}
		h := NoteMedia{Blobs: store}
		err := h.prove(t.Context(), item, id)
		valid := b.FileID == id && b.SHA1 == hash && b.Size == 6
		if (err == nil) != valid || store.reads != 1 {
			t.Fatalf("blob %+v: err=%v reads=%d", b, err, store.reads)
		}
	}
}

func TestMedia(t *testing.T) {
	s := &statetest.Store{}
	payload := []byte("sample")
	hash := fmt.Sprintf("%x", sha1.Sum(payload))
	b := &blobs{payload: payload, blob: Blob{FileID: "fid_" + hash[:24], SHA1: hash, Size: 6}}
	media := &NoteMedia{Store: s, Blobs: b}
	h := &Handler{Store: s, Media: media}
	p := obj{"type": "note_img", "size": 6, "sha1": hash}
	call := func(op string, params obj, code int) obj {
		method := "POST"
		if op == "policy" || op == "storage" {
			method = "GET"
		}
		return data(statetest.Call(t, media, method, "/local/note-media/"+op, params, code))
	}
	for _, key := range strings.Fields("encryptInfo encryptionInfo encryptType encryption encrypted isEncrypted") {
		call("request", state.Merge(p, obj{key: true}), 422)
	}
	for _, size := range []any{0, -1, true, "", maxBytes + 1, 1.5} {
		call("request", state.Merge(p, obj{"size": size}), 422)
	}
	media.Window = NewMediaWindow(nil, 0, nil)
	if call("policy", p, 200)["active"] != false {
		t.Fatal("open")
	}
	call("request", p, 503)
	media.Window = NewMediaWindow([]MediaItem{{"note_img", hash, 6}}, time.Now().UnixMilli()+60000, nil)
	if media.CheckUpload(Upload{Scope: "note-media:note_img", SHA1: hash, Size: 6}, 5) == nil {
		t.Fatal("size")
	}
	request := call("request", p, 200)
	if request["fileId"] != nil {
		t.Fatal("early file ID")
	}
	receipt := obj{"type": "note_img", "uploadId": request["uploadId"], "commitMeta": "fixture"}
	call("commit", receipt, 409)
	b.ready = true
	media.Window = nil
	call("commit", state.Merge(receipt, obj{"type": "note_rec"}), 409)
	s.FailWrite = true
	call("commit", receipt, 503)
	s.FailWrite = false
	img := call("commit", receipt, 200)
	if img["fileId"] != "nm_i_"+hash {
		t.Fatal("image ID")
	}
	b.dedup = true
	if call("request", p, 200)["existed"] != true {
		t.Fatal("dedup")
	}
	audio := call("request", state.Merge(p, obj{"type": "note_rec"}), 200)
	if audio["fileId"] != "nm_r_"+hash {
		t.Fatal("audio ID")
	}
	if !strings.HasSuffix(call("storage", img, 200)["downloadUrl"].(string), b.blob.FileID) {
		t.Fatal("download")
	}
	ref := obj{"fileId": img["fileId"], "digest": hash, "mimeType": "image/png"}
	batch := func(other obj, code int) {
		statetest.Call(t, h, "POST", noteBase+"/full/batch", obj{"batchContent": []obj{{"entry": obj{"content": "test"}}, {"entry": obj{"setting": obj{"data": []obj{ref, other}}}}}}, code)
	}
	for _, bad := range []obj{{"digest": "invalid"}, {"mimeType": "audio/mp4"}, {"encryptInfo": obj{}}, {"fileId": "missing"}} {
		batch(state.Merge(ref, bad), 409)
	}
	if s.Docs["notes/state.json"] != nil {
		t.Fatal("failed batch persisted")
	}
	batch(ref, 200)
	todo := todoBase + "/records"
	record := obj{"type": "entity", "contentJson": obj{"audioFileField": audio["fileId"], "audioFileSize": 6}}
	statetest.Call(t, h, "POST", todo, record, 200)
	statetest.Call(t, h, "POST", todo, state.Merge(record, obj{"audioFileSize": 7}), 409)
	b.payload = []byte("broken")
	call("storage", img, 409)
	call("request", p, 409)
	statetest.Call(t, h, "POST", todo+"/100000001/update", obj{"record": obj{"label": "new"}}, 409)
	statetest.Call(t, h, "POST", noteBase+"/note/300002", obj{"entry": obj{"content": "changed"}}, 409)
	statetest.Call(t, h, "POST", todo+"/100000001/delete", obj{"eTag": 1}, 200)
}
