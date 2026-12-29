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
