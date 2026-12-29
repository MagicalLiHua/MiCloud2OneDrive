package pdc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/provider"
)

type store struct {
	provider.StorageProvider
	sync.Mutex
	data map[string][]byte
	fail bool
}

func (s *store) GetJSON(_ context.Context, k string, v any) (bool, *provider.Error) {
	s.Lock()
	defer s.Unlock()
	b, ok := s.data[k]
	if !ok {
		return false, nil
	}
	if json.Unmarshal(b, v) != nil {
		return false, &provider.Error{Status: 502}
	}
	return true, nil
}

func (s *store) PutJSONAtomic(_ context.Context, k string, v any) *provider.Error {
	s.Lock()
	defer s.Unlock()
	if s.fail {
		return &provider.Error{Status: 503}
	}
	s.data[k], _ = json.Marshal(v)
	return nil
}

func (s *store) OpenBlob(_ context.Context, k string) (io.ReadCloser, error) {
	b, ok := s.data[k]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *store) PutBlob(_ context.Context, k string, _ ledger.BlobInfo, r io.Reader) error {
	b, e := io.ReadAll(r)
	s.data[k] = b
	return e
}

const base = "/mic/pdc/v4.1/apps/example/spaces/test/records"

func call(t *testing.T, h *Handler, method, path string, p obj, code int) obj {
	t.Helper()
	u, e := url.Parse(base + path)
	if e != nil {
		t.Fatal(e)
	}
	r, ok := h.Handle(t.Context(), method, u.EscapedPath(), u.Query(), p, "local")
	if !ok || r.StatusCode != code {
		t.Fatalf("%s: %#v", path, r)
	}
	v, _ := r.Body["data"].(obj)
	return v
}

func TestAtomicBatchAndFeed(t *testing.T) {
	s := &store{data: map[string][]byte{}}
	h := NewEngine(s, nil)
	call(t, h, "POST", "/batch", obj{"records": `[{"id":"a","parentId":"p"},{"id":"b","assetList":1}]`}, 400)
	if len(s.data) != 0 {
		t.Fatal("partial batch")
	}
	p := obj{"params": `{"data":{"record":{"id":"a","parentId":"p","contentJson":"{\"x\":1}"}}}`}
	call(t, h, "POST", "", p, 200)
	call(t, h, "POST", "/a/update", obj{"eTag": "0", "uniqueKey": "key"}, 409)
	s.fail = true
	call(t, h, "POST", "/a/delete", obj{}, 503)
	s.fail = false
	if call(t, h, "GET", "/a", nil, 200)["status"] != "normal" {
		t.Fatal("failed save leaked")
	}
	b := call(t, h, "POST", "/batch", obj{"batchContent": []obj{{"path": "/records/a/update", "params": obj{"eTag": 1, "assetList": []any{"s"}}, "ckey": "k"}, {"path": "/records/a/delete", "eTag": 1}}}, 200)
	list := b["list"].([]obj)
	if list[0]["ckey"] != "k" || list[1]["code"] != 409 {
		t.Fatal(list)
	}
	call(t, h, "POST", "/a/delete", obj{"eTag": 2}, 200)
	f := call(t, h, "GET", "?syncToken=2", nil, 200)
	if f["records"].([]obj)[0]["status"] != "deleted" {
		t.Fatal(f)
	}
	a := call(t, h, "GET", "?syncToken=3", nil, 200)["syncToken"].(string)
	if b := call(t, h, "GET", "?syncToken="+a, nil, 200)["syncToken"]; a == b || !strings.HasPrefix(a, "3:") {
		t.Fatal(a, b)
	}
}

func TestCursorSeeksWithinWatermarkTies(t *testing.T) {
	h := &Handler{}
	doc := obj{"watermark": 3, "records": obj{
		"a": obj{"id": "a", "watermark": 1},
		"b": obj{"id": "b", "watermark": 2},
		"c": obj{"id": "c", "watermark": 2},
		"d": obj{"id": "d", "watermark": 3},
	}}
	q := url.Values{"limit": {"1"}}
	for _, id := range []string{"a", "b", "c", "d"} {
		r := h.list(doc, "test", q, "", false)
		if r.StatusCode != 200 {
			t.Fatal(r)
		}
		page := r.Body["data"].(obj)
		if rows := page["records"].([]obj); len(rows) != 1 || rows[0]["id"] != id {
			t.Fatal(page)
		}
		q.Set("cursor", page["cursor"].(string))
	}
}

func TestScopedCursorsAndConcurrentWrites(t *testing.T) {
	s := &store{data: map[string][]byte{}}
	h := NewEngine(s, nil)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			r, _ := h.Handle(t.Context(), "POST", base, nil, obj{"id": fmt.Sprint(i), "parentId": "p"}, "")
			if r.StatusCode != 200 {
				t.Error(r)
			}
		})
	}
	wg.Wait()
	if call(t, h, "GET", "", nil, 200)["watermark"] != int64(20) {
		t.Fatal("lost update")
	}
	token := call(t, h, "GET", "/index?limit=2", nil, 200)["cursor"].(string)
	call(t, h, "GET", "/index?beginKey="+token, nil, 200)
	for _, p := range []string{"/index?limit=0", "/index?offset=0", "/index?type=a&type=b", "/index?cursor=" + token + "x", "/p/children?cursor=" + token, "/index?parentId=p&cursor=" + token} {
		call(t, h, "GET", p, nil, 400)
	}
	call(t, h, "GET", "/p/children?limit=3", nil, 200)
	call(t, h, "POST", "", obj{"uniqueKey": "new"}, 200)
	call(t, h, "GET", "/index?cursor="+token, nil, 409)
	call(t, NewEngine(s, nil), "GET", "/index?cursor="+token, nil, 400)
}

func TestAssets(t *testing.T) {
	s := &store{data: map[string][]byte{}}
	h := NewEngine(s, nil)
	call(t, h, "POST", "/assets/upload", nil, 503)
	h.Blobs = ledger.NewBlobEngine(s, t.TempDir())
	call(t, h, "POST", "/assets/upload", obj{"encryptInfo": obj{}}, 422)
	d := call(t, h, "POST", "/assets/upload", obj{"fullJson": `{"storage":{"size":3}}`}, 200)
	id := d["storage"].(obj)["upload_id"].(string)
	r, e := h.Blobs.AcceptUploadStream(t.Context(), id, strings.NewReader("abc"))
	if e != nil {
		t.Fatal(e)
	}
	call(t, h, "POST", "/assets/commit", obj{"uploadId": id, "upload_id": "wrong"}, 409)
	call(t, h, "POST", "/assets/commit", obj{"uploadId": id, "commitMeta": `{"size":4}`}, 409)
	data := call(t, h, "POST", "/assets/commit", obj{"uploadId": id, "commitMeta": r.CommitMeta}, 200)
	asset := data["assetInfo"].(obj)["assetId"].(string)
	if call(t, h, "GET", "/assets/"+asset+"/playurl", nil, 200)["playUrl"] != "local/kss/download/"+asset {
		t.Fatal("url")
	}
}
