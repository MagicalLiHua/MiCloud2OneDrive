package appbackup

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/provider"
)

type memory struct {
	sync.Mutex
	docs                                   map[string][]byte
	failRemove, failQueue, failAck, reject bool
	removed                                []string
	opened                                 []string
	saves                                  []document
}

func (m *memory) Quota(context.Context) (provider.QuotaInfo, *provider.Error) {
	return provider.QuotaInfo{Total: 100000}, nil
}

func (m *memory) GetJSON(_ context.Context, k string, v any) (bool, *provider.Error) {
	m.Lock()
	defer m.Unlock()
	b, ok := m.docs[k]
	if !ok {
		return false, nil
	}
	if json.Unmarshal(b, v) != nil {
		return false, &provider.Error{Status: 502}
	}
	return true, nil
}

func (m *memory) PutJSONAtomic(_ context.Context, k string, v any) *provider.Error {
	m.Lock()
	defer m.Unlock()
	if k == CleanupPath && m.failQueue {
		return &provider.Error{Status: 503}
	}
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	m.docs[k] = b
	return nil
}

func (m *memory) CompareAndSwapJSON(_ context.Context, k string, prev json.RawMessage, v any) (bool, error) {
	m.Lock()
	defer m.Unlock()
	if m.reject || !bytes.Equal(prev, m.docs[k]) {
		return false, nil
	}
	b, e := json.Marshal(v)
	if e != nil {
		return false, e
	}
	var d document
	if e = json.Unmarshal(b, &d); e != nil {
		return false, e
	}
	if m.failAck && len(d.Outbox) == 0 && bytes.Contains(prev, []byte("cleanupOutbox")) {
		return false, errors.New("ack failed")
	}
	m.docs[k] = b
	m.saves = append(m.saves, d)
	return true, nil
}

func (m *memory) OpenBlob(_ context.Context, k string) (io.ReadCloser, error) {
	m.Lock()
	defer m.Unlock()
	m.opened = append(m.opened, k)
	b, ok := m.docs[k]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memory) PutBlob(_ context.Context, k string, _ ledger.BlobInfo, r io.Reader) error {
	m.Lock()
	defer m.Unlock()
	b, e := io.ReadAll(r)
	if e != nil {
		return e
	}
	m.docs[k] = b
	return nil
}

func (m *memory) RemoveManifest(_ context.Context, path string) error {
	m.Lock()
	defer m.Unlock()
	m.removed = append(m.removed, path)
	if m.failRemove {
		return errors.New("unavailable")
	}
	delete(m.docs, path)
	return nil
}

type fixture struct {
	t *testing.T
	*Handler
	m *memory
}

func setup(t *testing.T) *fixture {
	s := &memory{docs: map[string][]byte{}}
	h := NewAppBackupV2(s, ledger.NewBlobEngine(s, t.TempDir()))
	h.MaxSnapshots = 2
	return &fixture{t, h, s}
}

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

func (f *fixture) call(route string, p obj, code int) obj {
	f.t.Helper()
	r, matched := f.Handle(f.t.Context(), "POST", "/mic/appbackup/v2/user/"+route, p, "http://local")
	if !matched || r.StatusCode != code {
		f.t.Fatalf("%s: got %#v expected %d", route, r, code)
	}
	return r.Body["data"].(obj)
}

func (f *fixture) put(name, path, data string) string {
	f.t.Helper()
	d := f.call("request_upload", obj{"fileMeta": obj{"pkgName": name, "filePath": path, "sha1": sha(data), "size": len(data)}}, 200)
	if d["existed"] == true {
		return d["fileId"].(string)
	}
	id := d["uploadId"].(string)
	r, e := f.Blobs.AcceptUploadStream(f.t.Context(), id, strings.NewReader(data))
	must(f.t, e)
	p := obj{"uploadId": id, "commitMeta": r.CommitMeta, "file_meta": id}
	d = f.call("upload_commit", p, 200)
	f.call("upload_commit", p, 200)
	return d["fileId"].(string)
}

func sha(s string) string { return fmt.Sprintf("%x", sha1.Sum([]byte(s))) }
func (f *fixture) generation(n string) obj {
	f.t.Helper()
	d := f.call("start", obj{"appList": []obj{{"pkgName": "example", "label": "gen<&>" + n, "expectedFileCount": 3}}}, 200)
	f.put("example", "base.apk", "apk"+n)
	f.put("example", "shared", "shared")
	f.put("example", "data", "data"+n)
	return f.call("total/task/operate", obj{"backupId": d["workingId"]}, 200)
}

func TestRestoreVerifiesPageOnly(t *testing.T) {
	f := setup(t)
	f.call("start", nil, 200)
	f.put("a", "first", "one")
	f.put("a", "second", "one")
	f.put("b", "base.apk", "two")
	f.put("b", "data", "three")
	f.call("total/task/operate", nil, 200)

	one, _ := ledger.BlobPath(sha("one"))
	two, _ := ledger.BlobPath(sha("two"))
	three, _ := ledger.BlobPath(sha("three"))
	f.m.opened = nil
	page := f.call("restore", obj{"limit": 1}, 200)
	if page["nextOffset"] != 1 || page["lastPage"] != false || !reflect.DeepEqual(f.m.opened, []string{one}) {
		t.Fatal(page, f.m.opened)
	}
	f.m.opened = nil
	page = f.call("restore", obj{"offset": 1, "limit": 1}, 200)
	if page["lastPage"] != true || !reflect.DeepEqual(f.m.opened, []string{two, three}) {
		t.Fatal(page, f.m.opened)
	}
	delete(f.m.docs, three)
	f.m.opened = nil
	f.call("restore", obj{"offset": 2}, 200)
	f.call("app/summary", nil, 200)
	if len(f.m.opened) != 0 {
		t.Fatal("unexpected read", f.m.opened)
	}
	f.call("restore", obj{"limit": 1}, 200)
	f.call("restore", obj{"offset": 1}, 409)
	// Even an off-page index mismatch must invalidate the entire manifest.
	delete(f.m.docs, ledger.BlobIndexPath)
	f.m.opened = nil
	f.call("restore", obj{"limit": 1}, 409)
	if len(f.m.opened) != 0 {
		t.Fatal("physical check before index validation")
	}
}

func TestRetainedViewsAndDelete(t *testing.T) {
	f := setup(t)
	a := f.generation("1")
	b := f.generation("2")
	id := a["snapshotId"].(string)
	path := manifestPath(id)
	raw := bytes.Clone(f.m.docs[path])
	if len(f.call("all_backups", nil, 200)["backupList"].([]obj)) != 2 {
		t.Fatal("retention")
	}
	restore := f.call("restore", obj{"snapshotId": id}, 200)["appList"].([]obj)
	if restore[0]["label"] != "gen<&>1" {
		t.Fatal(restore)
	}
	f.call("request_download", obj{"fileId": restore[0]["fileId"], "backupId": a["backupId"]}, 200)
	f.call("pkg/batch_delete", obj{"backupId": a["backupId"], "packageList": []string{"example", "example"}}, 200)
	if !bytes.Equal(raw, f.m.docs[path]) {
		t.Fatal("mutated immutable snapshot")
	}
	f.call("restore", obj{"snapshotId": id}, 404)
	f.call("restore", obj{"backupId": b["backupId"]}, 200)
	path = manifestPath(b["snapshotId"].(string))
	f.m.docs[path] = bytes.Replace(f.m.docs[path], []byte("gen"), []byte("bad"), 1)
	f.call("restore", nil, 409)
}

func TestCrashReplayAndManifestOnly(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.MaxSnapshots = 1
	a := f.generation("1")
	id := a["snapshotId"].(string)
	f.m.failRemove = true
	b := f.generation("2")
	bid := b["snapshotId"].(string)
	if !reflect.DeepEqual(b["cleanupPending"], []string{id}) {
		t.Fatal(b)
	}
	last := f.m.saves[len(f.m.saves)-1]
	batch := last.Outbox[bid]
	if !reflect.DeepEqual(batch.Pruned, []string{id}) || !reflect.DeepEqual(batch.Candidates, names(map[string]bool{sha("apk1"): true, sha("data1"): true, sha("shared"): true})) {
		t.Fatal(batch)
	}
	r, e := f.ReplayCleanupOutbox(ctx)
	must(t, e)
	if !r.Skipped {
		t.Fatal(r)
	}
	restarted := NewAppBackupV2(f.m, ledger.NewBlobEngine(f.m, t.TempDir()))
	q := NewBackupCleanupQueue(f.m, restarted.RemoveUnretainedManifest)
	restarted.CleanupQueue = q
	now := int64(0)
	q.Clock = func() int64 { return now }
	f.m.failQueue = true
	if _, e = restarted.ReplayCleanupOutbox(ctx); e == nil {
		t.Fatal("lost queue failure")
	}
	f.m.failQueue = false
	f.m.failAck = true
	if _, e = restarted.ReplayCleanupOutbox(ctx); e == nil {
		t.Fatal("lost ack failure")
	}
	if !bytes.Contains(f.m.docs[StatePath], []byte("cleanupOutbox")) {
		t.Fatal("early ack")
	}
	s, e := q.Drain(ctx, 32)
	must(t, e)
	if s.Deferred != 4 {
		t.Fatal(s)
	}
	f.m.failAck = false
	r, e = restarted.ReplayCleanupOutbox(ctx)
	must(t, e)
	if r.Replayed != 1 || r.Enqueued != 0 || bytes.Contains(f.m.docs[StatePath], []byte("cleanupOutbox")) {
		t.Fatal(r)
	}
	f.m.failRemove = false
	s, e = q.Drain(ctx, 32)
	must(t, e)
	if s.Removed != 0 {
		t.Fatal("replay reset backoff")
	}
	now = 60001
	s, e = q.Drain(ctx, 32)
	must(t, e)
	if s.Removed != 1 || s.Deferred != 3 || f.m.docs[manifestPath(id)] != nil {
		t.Fatal(s)
	}
	if removed, e := restarted.RemoveUnretainedManifest(ctx, bid); e != nil || removed {
		t.Fatal("retained", e)
	}
	for _, path := range f.m.removed {
		if path != manifestPath(id) {
			t.Fatal("unexpected delete", path)
		}
	}
	for _, sha := range batch.Candidates {
		path, _ := ledger.BlobPath(sha)
		if f.m.docs[path] == nil {
			t.Fatal("blob removed")
		}
	}
}

type enqueueFunc func(context.Context, CleanupBatch) (int, error)

func (f enqueueFunc) Enqueue(c context.Context, b CleanupBatch) (int, error) { return f(c, b) }
func TestCASAndHandoff(t *testing.T) {
	f := setup(t)
	f.MaxSnapshots = 1
	a := f.generation("a")
	f.call("start", nil, 200)
	f.put("example", "data", "new")
	f.m.reject = true
	f.call("total/task/operate", nil, 409)
	if len(f.m.removed) != 0 || bytes.Contains(f.m.docs[StatePath], []byte("cleanupOutbox")) {
		t.Fatal("side effects of rejected CAS")
	}
	f.m.reject = false
	calls := 0
	f.CleanupQueue = enqueueFunc(func(c context.Context, b CleanupBatch) (int, error) {
		calls++
		f.call("summary", nil, 200)
		if !bytes.Contains(f.m.docs[StatePath], []byte("cleanupOutbox")) {
			t.Fatal("outbox absent")
		}
		if calls == 1 {
			return 0, errors.New("down")
		}
		if !reflect.DeepEqual(b.Pruned, []string{a["snapshotId"].(string)}) {
			t.Fatal("missing replay", b)
		}
		return 1, nil
	})
	f.call("total/task/operate", nil, 200)
	if len(f.m.removed) != 1 {
		t.Fatal("failed to prune")
	}
	r, e := f.ReplayCleanupOutbox(t.Context())
	must(t, e)
	if calls != 2 || r.Replayed != 1 {
		t.Fatal(calls, r)
	}
	f.m.docs[StatePath] = []byte(`{"devices":{},"tasks":{},"cleanupOutbox":{"bad":{"candidateBlobs":[],"prunedSnapshotIds":["../bad"]}}}`)
	if _, e = f.ReplayCleanupOutbox(t.Context()); e == nil || calls != 2 {
		t.Fatal("malformed outbox")
	}
}

func TestWorkingIDAndTaskChecks(t *testing.T) {
	f := setup(t)
	d := f.call("start", obj{"expectedFileCount": 1}, 200)
	req := obj{"workingId": d["workingId"], "fileMeta": obj{"pkgName": "p", "filePath": "f"}}
	id := f.call("request_upload", req, 200)["uploadId"].(string)
	f.call("request_upload", req, 409)
	f.call("total/task/operate", nil, 409)
	_, e := f.Blobs.AcceptUploadStream(t.Context(), id, strings.NewReader("data"))
	must(t, e)
	f.call("start", nil, 200)
	f.call("upload_commit", obj{"uploadId": id}, 409)
	f.call("request_upload", req, 409)
	list := f.call("apk/data/file/exists", obj{"appFiles": obj{"pkgName": "p", "data": []obj{{"filePath": "f", "sha1": sha("data")}}}}, 200)
	if list["list"].([]obj)[0]["exist"] != true {
		t.Fatal(list)
	}
	tasks := f.call("pkg/task/operate", obj{"name": "p"}, 200)
	f.call("pkg/task/query", nil, 200)
	f.call("total/task/query", obj{"taskId": tasks["taskList"].([]obj)[0]["taskId"]}, 404)
	total := f.call("total/task/operate", nil, 200)
	f.call("total/task/query", obj{"taskId": total["taskId"]}, 200)
	f.call("apk/data/file/list", obj{"pkgName": "p"}, 200)
	path, _ := ledger.BlobPath(sha("data"))
	f.m.docs[path] = []byte("evil")
	f.call("restore", nil, 409)
}

func TestScheduler(t *testing.T) {
	m := setup(t).m
	ctx := t.Context()
	calls := 0
	runner := func(context.Context, string) error {
		calls++
		if calls == 1 {
			return errors.New("retry")
		}
		return nil
	}
	s, e := NewCloudScheduler(m, runner, []string{"appbackup"})
	must(t, e)
	now := int64(0)
	s.Clock = func() int64 { return now }
	for _, name := range config.ExcludedPackages {
		for _, v := range []string{name, strings.ToUpper(name)} {
			if IsAllowedSchedulerModule(v) || s.Configure(ctx, v, true, 0) == nil {
				t.Fatal(v)
			}
			if _, e = NewCloudScheduler(m, runner, []string{v}); e == nil {
				t.Fatal("excluded", v)
			}
		}
	}
	if s.Configure(ctx, "other", true, 0) == nil || s.Configure(ctx, "appbackup", true, 1) == nil {
		t.Fatal("configuration")
	}
	tick := func(want string) {
		t.Helper()
		r, e := s.Tick(ctx)
		must(t, e)
		if r.Results["appbackup"] != want {
			t.Fatalf("got %v want %q", r, want)
		}
	}
	tick("")
	must(t, s.Configure(ctx, "appbackup", true, 0))
	s.Constraints = func(context.Context, string) (Conditions, error) { return Conditions{}, nil }
	tick("blocked")
	s.Constraints = nil
	tick("failed")
	tick("")
	now = 60000
	tick("success")
	tick("")
	if calls != 2 {
		t.Fatal(calls)
	}
	now += 86400000
	s.Runner = func(c context.Context, k string) error {
		r, e := s.Tick(c)
		if e != nil || !r.Busy {
			t.Fatal("double runner")
		}
		return s.Configure(c, k, false, 0)
	}
	tick("success")
	now += 86400000
	tick("")
}
