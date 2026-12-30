package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
)

// Write implements the Gallery state-store contract. snapshot is the full
// post-transaction state. A nil delta, a large frame, or an inclusive limit
// stages a new base. Unlike explicit Compact, this consumes one sequence.
func (l *GalleryDeltaLedger) Write(ctx context.Context, snapshot GalleryState, delta []Operation, guard func() error) error {
	return l.WriteWithAttempt(ctx, snapshot, delta, guard, nil)
}

// WriteDelta attempts a delta-only publication without requiring the caller to
// materialize a full snapshot map. It returns (false, nil) before calling
// attempt or touching remote storage whenever a base snapshot is needed.
func (l *GalleryDeltaLedger) WriteDelta(ctx context.Context, tagCounter, idCounter int64, delta []Operation, guard func() error, attempt func()) (bool, error) {
	if delta == nil || len(delta) > 4096 {
		return false, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Clock()
	raw, err := l.head(ctx)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return true, err
	}
	if l.verified != "" && string(raw) != l.verified {
		return true, ErrDelta
	}
	p, parseErr := ParseDeltaPointer(raw)
	if parseErr != nil {
		return false, nil
	}
	if l.verified == "" {
		if _, e := ReplayGallery(ctx, p, l.Store); e != nil {
			return true, e
		}
	}
	reason, e := p.CompactionStatus(l.MaxDeltas, l.MaxDeltaBytesRatio)
	if e != nil {
		return true, e
	}
	if reason != "" {
		return false, nil
	}
	frameBytes, e := WireJSON(frame{p.HeadSeq + 1, p.BaseSeq, p.HeadSHA256, p.tipBytes(), delta, now})
	if e != nil || len(frameBytes) > maxFrame-512 {
		return false, nil
	}
	plan, e := EncodeDelta(p, delta, now)
	if e != nil {
		return true, e
	}
	c := plan.Pointer.Counters
	if c.Tag != tagCounter || c.ID != idCounter {
		return true, ErrDelta
	}
	return true, l.publish(ctx, plan.Path, plan.Bytes, plan.Pointer, guard, attempt)
}

// WriteWithAttempt calls attempt synchronously once, immediately before the
// first remote write. Head reads, validation and guard failures are free.
func (l *GalleryDeltaLedger) WriteWithAttempt(ctx context.Context, snapshot GalleryState, delta []Operation, guard func() error, attempt func()) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Clock()
	raw, err := l.head(ctx)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var plan Plan
	var active string
	var seq int64
	if err == nil {
		if l.verified != "" && string(raw) != l.verified {
			return ErrDelta
		}
		p, parseErr := ParseDeltaPointer(raw)
		if parseErr != nil {
			// The only legal non-delta heads are verified pre-v1 or gzip documents.
			_, path, _, e := l.load(ctx)
			if e != nil {
				return e
			}
			active = path
		} else {
			if l.verified == "" {
				if _, e := ReplayGallery(ctx, p, l.Store); e != nil {
					return e
				}
			}
			reason, e := p.CompactionStatus(l.MaxDeltas, l.MaxDeltaBytesRatio)
			if e != nil {
				return e
			}
			active = p.Base.Path
			seq = min(p.HeadSeq+1, MaxSafeInteger)
			if reason == "" && delta != nil && len(delta) <= 4096 {
				frameBytes, e := WireJSON(frame{p.HeadSeq + 1, p.BaseSeq, p.HeadSHA256, p.tipBytes(), delta, now})
				if e == nil && len(frameBytes) <= maxFrame-512 {
					plan, e = EncodeDelta(p, delta, now)
					if e != nil {
						return e
					}
					// Counters and top-level shape are cheap to check without encoding all items.
					if _, has := snapshot["format"]; has {
						return ErrDelta
					}
					if _, has := snapshot["gzPath"]; has {
						return ErrDelta
					}
					for _, k := range []string{"items", "albums", "thumbnails"} {
						if obj(snapshot[k]) == nil {
							return ErrDelta
						}
					}
					c := plan.Pointer.Counters
					if !sameNumber(snapshot["tagCounter"], c.Tag) || !sameNumber(snapshot["idCounter"], c.ID) {
						return ErrDelta
					}
				}
			}
		}
	} else if l.verified != "" {
		return ErrDelta
	}
	if plan.Path == "" {
		plan, err = EncodeBase(snapshot, active, seq, now)
		if err != nil {
			return err
		}
	}
	return l.publish(ctx, plan.Path, plan.Bytes, plan.Pointer, guard, attempt)
}

func sameNumber(x any, n int64) bool {
	raw, e := json.Marshal(x)
	var value int64
	return e == nil && string(raw) != "null" && json.Unmarshal(raw, &value) == nil && value == n
}
