package ledger

import (
	"errors"
	"io/fs"
	"testing"
)

func TestStateStoreWrite(t *testing.T) {
	ctx := t.Context()
	m := mem()
	l := NewGalleryDeltaLedger(m)
	l.MaxDeltaBytesRatio = 100
	l.MaxDeltas = 1
	if _, e := l.Read(ctx); !errors.Is(e, fs.ErrNotExist) {
		t.Fatal(e)
	}
	s := initial()
	calls := 0
	guard := func() error { calls++; return nil }
	must(t, l.Write(ctx, s, nil, guard))
	s["idCounter"] = 1
	s["tagCounter"] = 1
	obj(s["items"])["1"] = ops(1)[0]["value"]
	obj(s["thumbnails"])["1"] = ops(1)[0]["thumbnails"]
	must(t, l.Write(ctx, s, ops(1), guard))
	p, e := ParseDeltaPointer(m.data[GalleryHead])
	must(t, e)
	if p.HeadSeq != 1 || p.BaseSeq != 0 || calls != 4 {
		t.Fatal(p, calls)
	}
	must(t, l.Write(ctx, s, ops(1), guard))
	next, e := ParseDeltaPointer(m.data[GalleryHead])
	must(t, e)
	if next.BaseSeq != 2 || next.Base.Path != Slot1 {
		t.Fatal(next)
	}
	delete(m.data, Slot1)
	if _, e = l.Read(ctx); !errors.Is(e, ErrDelta) {
		t.Fatal("missing generation treated as empty", e)
	}
	delete(m.data, GalleryHead)
	if _, e = l.Read(ctx); !errors.Is(e, ErrDelta) {
		t.Fatal("lost pointer treated as empty", e)
	}
}

func TestWriteAttemptBoundary(t *testing.T) {
	ctx := t.Context()
	m := mem()
	l := NewGalleryDeltaLedger(m)
	state := initial()
	must(t, l.Write(ctx, state, nil, nil))
	calls := 0
	attempt := func() { calls++ }
	head := m.data[GalleryHead]
	m.data[GalleryHead] = []byte("{}")
	if err := l.WriteWithAttempt(ctx, state, nil, nil, attempt); !errors.Is(err, ErrDelta) || calls != 0 {
		t.Fatal("stale head charged", err, calls)
	}
	m.data[GalleryHead] = head
	deny := func() error { return fs.ErrPermission }
	if err := l.WriteWithAttempt(ctx, state, nil, deny, attempt); !errors.Is(err, fs.ErrPermission) || calls != 0 {
		t.Fatal("guard rejection charged", err, calls)
	}
	m.fail = GalleryHead
	if err := l.WriteWithAttempt(ctx, state, nil, nil, attempt); err == nil || calls != 1 {
		t.Fatal("failed publication not counted exactly once", err, calls)
	}
}
