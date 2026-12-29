package ledger

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"testing"
)

type headReadback struct {
	*memory
	reads int
	fault string
}

func (m *headReadback) ReadBytes(ctx context.Context, key string, limit int) ([]byte, error) {
	if key == GalleryHead {
		m.reads++
		switch m.fault {
		case "missing":
			return nil, fs.ErrNotExist
		case "unavailable":
			return nil, context.DeadlineExceeded
		case "different":
			// The normal JSON read still returns the intended pointer.
			raw := bytes.Clone(m.data[key])
			raw[len(raw)-1] ^= 1
			return raw, nil
		case "whitespace":
			return append(bytes.Clone(m.data[key]), ' '), nil
		}
	}
	return m.memory.ReadBytes(ctx, key, limit)
}

func TestPointerReadback(t *testing.T) {
	for _, fault := range []string{"different", "missing", "unavailable", "whitespace"} {
		t.Run(fault, func(t *testing.T) {
			m := &headReadback{memory: mem()}
			l := NewGalleryDeltaLedger(m)
			ctx := t.Context()
			_, err := l.Initialize(ctx, initial())
			if err != nil || m.reads != 1 || l.verified == "" {
				t.Fatal("initial readback", err, m.reads)
			}
			m.fault = fault
			_, err = l.Append(ctx, ops(1))
			expected := ErrDelta
			if fault == "unavailable" {
				expected = context.DeadlineExceeded
			}
			if !errors.Is(err, expected) || m.reads != 2 || l.verified != "" {
				t.Fatal("unverified publication", err, m.reads, l.verified)
			}
		})
	}
}
