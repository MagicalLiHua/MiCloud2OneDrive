package ledger

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"testing"

	"github.com/huali/m2od/internal/provider"
)

type memory struct {
	sync.Mutex
	data    map[string][]byte
	fail    string
	corrupt bool
}

func mem() *memory { return &memory{data: map[string][]byte{}} }
func (m *memory) GetJSON(_ context.Context, k string, out any) (bool, *provider.Error) {
	m.Lock()
	defer m.Unlock()
	b, ok := m.data[k]
	if !ok {
		return false, nil
	}
	if json.Unmarshal(b, out) != nil {
		return false, &provider.Error{Status: 502}
	}
	return true, nil
}

func (m *memory) PutJSONAtomic(_ context.Context, k string, v any) *provider.Error {
	m.Lock()
	defer m.Unlock()
	if k == m.fail {
		return &provider.Error{Status: 503}
	}
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	m.data[k] = b
	return nil
}

func (m *memory) ReadBytes(_ context.Context, k string, limit int) ([]byte, error) {
	m.Lock()
	defer m.Unlock()
	b, ok := m.data[k]
	if !ok {
		return nil, fs.ErrNotExist
	}
	if len(b) > limit {
		return nil, ErrDelta
	}
	return bytes.Clone(b), nil
}

func (m *memory) PutBytesAtomic(_ context.Context, k string, b []byte, h string) error {
	m.Lock()
	defer m.Unlock()
	if fmt.Sprintf("%x", sha1.Sum(b)) != h {
		return ErrDelta
	}
	m.data[k] = bytes.Clone(b)
	if m.corrupt {
		m.data[k][0] ^= 1
	}
	return nil
}

func (m *memory) OpenBlob(ctx context.Context, k string) (io.ReadCloser, error) {
	b, e := m.ReadBytes(ctx, k, 1<<26)
	if e != nil {
		return nil, e
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memory) PutBlob(ctx context.Context, k string, i BlobInfo, r io.Reader) error {
	b, e := io.ReadAll(r)
	if e != nil {
		return e
	}
	return m.PutBytesAtomic(ctx, k, b, i.SHA1)
}

func initial() GalleryState {
	return GalleryState{"items": GalleryState{}, "albums": GalleryState{}, "thumbnails": GalleryState{}, "tagCounter": 0, "idCounter": 0}
}

func ops(n int) []Operation {
	id := fmt.Sprint(n)
	return []Operation{{"op": "upsertItem", "id": id, "value": GalleryState{"id": id, "memo": "<&>\u2028"}, "thumbnails": GalleryState{"small": true}}, {"op": "setCounters", "tagCounter": n, "idCounter": n}}
}

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

func TestJSFixture(t *testing.T) {
	// Produced by encodeBase + encodeDelta from gallery-delta-codec.mjs.
	p, e := ParseDeltaPointer([]byte(`{"format":"m2od-gallery-delta-v1","base":{"path":"gallery/state.json.gz","bytes":69,"sha256":"8b2ae788fa8fc5e17718e795a9273b89eb7cd6e18da4c4975aac28a327250abd","quickXor":"oZ079qUIEnK+drnFK2+EH/co7/0="},"baseSeq":0,"deltas":[200],"deltaBytes":200,"headSeq":1,"headSha256":"facb6bfc2067c953873c45f35d04605fb18feab58b6520995139aa54106d4625","counters":{"tagCounter":1,"idCounter":2},"updatedAt":2}`))
	must(t, e)
	m := mem()
	m.data[Slot0], e = base64.StdEncoding.DecodeString("H4sIAAAAAAAAE6tWKklMd84vzStJLVKyMtBRykxB5iXmJJXmFitZVdfqKGWWpMKYJRmluUl5iZk5YH4tAAMCebZFAAAA")
	must(t, e)
	m.data[framePath(p.HeadSHA256)], e = base64.StdEncoding.DecodeString("H4sIAAAAAAAAE0WMsU4DMRAF/+UVqVzETny2VwiJUFGnjFKs7Q0gAXc570Wg0/17BETQvXnSzIwmZ5A1yNxk/73XBsMol/0LO9+BELNjCTGeOJ6KFxuCjRKS5+TCJsckOZTaiY2Vt2WbgmcuLvLGBefXnCt+e7svlQbqkkE/NNBhRj+AMA1NRn1SeYfBawXhEwYXfpsENP8/Kk1BuFvdY1nMTW6ij/30oTK2H/sGIGeg/PyHdjkalFFYpT4oyC1XUfBbjvkAAAA=")
	must(t, e)
	m.PutJSONAtomic(t.Context(), GalleryHead, p)
	l := NewGalleryDeltaLedger(m)
	want := `{"tagCounter":1,"idCounter":2,"albums":{},"items":{"x":{"id":"x","test":"<&>"}},"thumbnails":{}}`
	for i := 0; i < 3; i++ {
		got, e := l.ReadJSON(t.Context())
		must(t, e)
		if string(got) != want {
			t.Fatalf("wire order: %s", got)
		}
		if i == 0 {
			_, e = l.Compact(t.Context())
			must(t, e)
		} else if i == 1 {
			_, e = l.RollbackToLegacy(t.Context())
			must(t, e)
		}
	}
	s, e := l.Read(t.Context())
	must(t, e)
	if obj(obj(s["items"])["x"])["test"] != "<&>" {
		t.Fatal(s)
	}
}

func TestLedgerChainAndMigration(t *testing.T) {
	ctx := t.Context()
	m := mem()
	l := NewGalleryDeltaLedger(m)
	p, e := l.Initialize(ctx, initial())
	must(t, e)
	var first string
	for i := 1; i <= 64; i++ {
		prev := p
		p, e = l.Append(ctx, ops(i))
		must(t, e)
		path := framePath(p.HeadSHA256)
		if i == 1 {
			first = path
		}
		b := m.data[path]
		if fmt.Sprintf("%x", sha256.Sum256(b)) != p.HeadSHA256 {
			t.Fatal("hash not over gzip")
		}
		raw, e := unpack(b, maxFrame, true)
		must(t, e)
		var f frame
		must(t, json.Unmarshal(raw, &f))
		if f.PrevSHA256 != prev.HeadSHA256 || f.PrevBytes != prev.tipBytes() {
			t.Fatal("bad link")
		}
	}
	if len(p.Deltas) != 4 || len(m.data[GalleryHead]) >= 512 {
		t.Fatal(p)
	}
	if _, e = l.Append(ctx, ops(65)); e == nil {
		t.Fatal("overflow")
	}
	saved := m.data[first]
	for _, bad := range [][]byte{nil, saved[:len(saved)-1], m.data[framePath(p.HeadSHA256)]} {
		m.data[first] = bad
		if _, e = l.Read(ctx); e == nil {
			t.Fatal("bad chain")
		}
	}
	m.data[first] = saved
	next, e := l.Compact(ctx)
	must(t, e)
	if next.Base.Path != Slot1 || next.HeadSeq != 64 || next.BaseSeq != 64 {
		t.Fatal(next)
	}
	_, e = l.Append(ctx, []Operation{{"op": "deleteItem", "id": "1"}, {"op": "upsertAlbum", "id": "test", "value": GalleryState{}}})
	must(t, e)
	legacy, e := l.RollbackToLegacy(ctx)
	must(t, e)
	if legacy.ItemCount != 63 || legacy.GZPath != Slot0 {
		t.Fatal(legacy)
	}
	s, e := NewGalleryDeltaLedger(m).Read(ctx)
	must(t, e)
	if obj(s["thumbnails"])["1"] != nil || obj(s["albums"])["test"] == nil {
		t.Fatal("lost operation")
	}
	if _, e = l.Append(ctx, ops(65)); e == nil {
		t.Fatal("implicit migration")
	}
	next, e = l.Compact(ctx)
	must(t, e)
	if next.HeadSeq != 0 || next.Base.Path != Slot1 {
		t.Fatal(next)
	}
	delete(m.data, GalleryHead)
	if _, e = l.Initialize(ctx, initial()); e == nil {
		t.Fatal("orphan overwritten")
	}
}

func TestRehashedCorruption(t *testing.T) {
	m := mem()
	ctx := t.Context()
	l := NewGalleryDeltaLedger(m)
	_, e := l.Initialize(ctx, initial())
	must(t, e)
	p, e := l.Append(ctx, ops(1))
	must(t, e)
	b := m.data[framePath(p.HeadSHA256)]
	raw, e := unpack(b, maxFrame, true)
	must(t, e)
	cases := [][]byte{b[:len(b)-3], append(bytes.Clone(b), 0), []byte("bad")}
	for _, v := range [][]byte{append([]byte(" "), raw...), {0xff}, bytes.Replace(raw, []byte(`"seq":1`), []byte(`"seq":2`), 1), bytes.Replace(raw, []byte(`"seq":1`), []byte(`"seq":1,"seq":1`), 1), bytes.Replace(raw, []byte("upsertItem"), []byte("bad"), 1), bytes.Repeat([]byte("a"), maxFrame+1)} {
		bad, e := compress(v, maxBase)
		must(t, e)
		cases = append(cases, bad)
	}
	for i, bad := range cases {
		q := p
		q.HeadSHA256 = digest(bad)
		q.Deltas = []int{len(bad)}
		q.DeltaBytes = len(bad)
		m.data[framePath(q.HeadSHA256)] = bad
		if _, e = ReplayGallery(ctx, q, m); e == nil {
			t.Errorf("accepted %d", i)
		}
	}
	for _, o := range [][]Operation{ops(0), {{"op": "deleteItem", "id": "__proto__"}}, {{"op": "deleteAlbum", "id": "x", "extra": 1}}, {{"op": "upsertItem", "id": "a", "value": GalleryState{"x": strings.Repeat("x", maxFrame)}}}} {
		if _, e = EncodeDelta(p, o, 5); e == nil {
			t.Error("accepted invalid ops")
		}
	}
	q := p
	q.Base.Path = "../other"
	if q.Validate() == nil {
		t.Fatal("path")
	}
	q = p
	q.Base.QuickXor = strings.Repeat("A", 27) + "="
	if _, e = ReplayGallery(ctx, q, m); e == nil {
		t.Fatal("quickxor")
	}
	if _, e = ParseDeltaPointer(append([]byte(`{"extra":0,`), m.data[GalleryHead][1:]...)); e == nil {
		t.Fatal("extra")
	}
}

func TestPublicationBarriers(t *testing.T) {
	ctx := t.Context()
	m := mem()
	l := NewGalleryDeltaLedger(m)
	_, e := l.Initialize(ctx, initial())
	must(t, e)
	before := string(m.data[GalleryHead])
	m.corrupt = true
	if _, e = l.Append(ctx, ops(1)); e == nil {
		t.Fatal("readback")
	}
	m.corrupt = false
	calls := 0
	l.BeforePublish = func() error {
		calls++
		if calls == 2 {
			return errors.New("revoked")
		}
		return nil
	}
	if _, e = l.Append(ctx, ops(2)); e == nil {
		t.Fatal("revocation")
	}
	l.BeforePublish = nil
	m.fail = GalleryHead
	if _, e = l.Append(ctx, ops(3)); e == nil {
		t.Fatal("write")
	}
	if string(m.data[GalleryHead]) != before {
		t.Fatal("changed head")
	}
	_, e = l.Read(ctx)
	must(t, e)
}
