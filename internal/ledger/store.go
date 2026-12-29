package ledger

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"
)

// ReadBytes must return fs.ErrNotExist for absence and bound the body by limit.
type ByteReader interface {
	ReadBytes(ctx context.Context, path string, limit int) ([]byte, error)
}

// PutBytesAtomic must replace an inactive slot, unlike a create-only PUT.
type GalleryStore interface {
	JSONStore
	ByteReader
	PutBytesAtomic(ctx context.Context, path string, data []byte, sha1 string) error
}

func verified(ctx context.Context, r ByteReader, path string, n int, h string) ([]byte, error) {
	b, e := r.ReadBytes(ctx, path, n)
	if errors.Is(e, fs.ErrNotExist) {
		return nil, ErrDelta
	}
	if e != nil {
		return nil, e
	}
	if len(b) != n || digest(b) != h {
		return nil, ErrDelta
	}
	return b, nil
}

func ReplayGallery(ctx context.Context, p DeltaPointer, r ByteReader) (GalleryState, error) {
	return replay(ctx, p, r, nil)
}

func replay(ctx context.Context, p DeltaPointer, r ByteReader, ordered *orderedReplay) (GalleryState, error) {
	if e := p.Validate(); e != nil {
		return nil, e
	}
	h, n, total := p.HeadSHA256, p.tipBytes(), 0
	var reverse [][]Operation
	for seq := p.HeadSeq; seq > p.BaseSeq; seq-- {
		i := len(p.Deltas) - 1 - len(reverse)
		if n <= 0 || n > maxFrame || i >= 0 && p.Deltas[i] != n {
			return nil, ErrDelta
		}
		b, e := verified(ctx, r, framePath(h), n, h)
		if e != nil {
			return nil, e
		}
		raw, e := unpack(b, maxFrame, true)
		var f frame
		if e != nil ||
			!exact(raw, &f) ||
			f.Seq != seq ||
			f.BaseSeq != p.BaseSeq ||
			!shaPattern.MatchString(f.PrevSHA256) ||
			!safe(f.CreatedAt) ||
			seq == p.HeadSeq && f.CreatedAt != p.UpdatedAt ||
			apply(f.Ops, &Counters{}, nil) != nil {
			return nil, ErrDelta
		}
		if ordered != nil {
			if e := ordered.push(raw); e != nil {
				return nil, e
			}
		}
		reverse = append(reverse, f.Ops)
		total += n
		h, n = f.PrevSHA256, f.PrevBytes
	}
	if total != p.DeltaBytes || h != p.Base.SHA256 || n != p.Base.Bytes {
		return nil, ErrDelta
	}
	b, e := verified(ctx, r, p.Base.Path, n, h)
	if e != nil {
		return nil, e
	}
	if QuickXorHash(b) != p.Base.QuickXor {
		return nil, ErrDelta
	}
	raw, e := unpack(b, maxBase, true)
	var s GalleryState
	if e != nil || json.Unmarshal(raw, &s) != nil || !shape(s) {
		return nil, ErrDelta
	}
	if ordered != nil {
		ordered.base = raw
	}
	c, _ := counters(s)
	for i := len(reverse) - 1; i >= 0; i-- {
		if e = apply(reverse[i], &c, s); e != nil {
			return nil, e
		}
	}
	if c != p.Counters {
		return nil, ErrDelta
	}
	return s, nil
}

// GalleryDeltaLedger owns both slots. Use one serialized writer per store.
type GalleryDeltaLedger struct {
	Store              GalleryStore
	Clock              func() int64
	BeforePublish      func() error
	MaxDeltas          int
	MaxDeltaBytesRatio float64
	mu                 sync.Mutex
	verified           string
}

func NewGalleryDeltaLedger(s GalleryStore) *GalleryDeltaLedger {
	return &GalleryDeltaLedger{Store: s, Clock: func() int64 { return time.Now().UnixMilli() }, MaxDeltas: 64, MaxDeltaBytesRatio: 0.25}
}

func (l *GalleryDeltaLedger) head(ctx context.Context) (json.RawMessage, error) {
	var raw json.RawMessage
	found, e := l.Store.GetJSON(ctx, GalleryHead, &raw)
	if e != nil {
		return nil, e
	}
	if !found {
		// A missing head with a staged generation must never become a fresh gallery.
		for _, path := range []string{Slot0, Slot1} {
			_, err := l.Store.ReadBytes(ctx, path, maxBase)
			if err == nil {
				return nil, ErrDelta
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
		return nil, fs.ErrNotExist
	}
	if len(raw) == 0 {
		return nil, ErrDelta
	}
	return raw, nil
}

func (l *GalleryDeltaLedger) load(ctx context.Context) (GalleryState, string, int64, error) {
	return l.readOrdered(ctx, nil)
}

func (l *GalleryDeltaLedger) readOrdered(ctx context.Context, ordered *orderedReplay) (GalleryState, string, int64, error) {
	l.verified = ""
	raw, e := l.head(ctx)
	if e != nil {
		return nil, "", 0, e
	}
	var data GalleryState
	if json.Unmarshal(raw, &data) != nil || data == nil {
		return nil, "", 0, ErrDelta
	}
	if _, ok := data["format"]; !ok {
		if _, has := data["gzPath"]; !has && obj(data["items"]) != nil && obj(data["albums"]) != nil && obj(data["thumbnails"]) != nil {
			if ordered != nil {
				ordered.base = raw
			}
			return data, "", 0, nil
		}
	}
	if data["format"] == LegacyFormat {
		var p LegacyPointer
		if json.Unmarshal(raw, &p) != nil ||
			!slot(p.GZPath) ||
			!shaPattern.MatchString(p.SHA256) ||
			p.RawBytes <= 0 ||
			p.RawBytes > maxBase ||
			p.GZBytes <= 0 ||
			p.GZBytes > maxBase ||
			!safe(p.TagCounter) ||
			data["itemCount"] != float64(p.ItemCount) ||
			data["tagCounter"] != float64(p.TagCounter) {
			return nil, "", 0, ErrDelta
		}
		b, e := verified(ctx, l.Store, p.GZPath, p.GZBytes, p.SHA256)
		if e != nil {
			return nil, "", 0, e
		}
		body, e := unpack(b, p.RawBytes, false)
		var s GalleryState
		if e != nil ||
			len(body) != p.RawBytes ||
			json.Unmarshal(body, &s) != nil ||
			!shape(s) ||
			len(obj(s["items"])) != p.ItemCount ||
			s["tagCounter"] != float64(p.TagCounter) {
			return nil, "", 0, ErrDelta
		}
		if ordered != nil {
			ordered.base = body
		}
		return s, p.GZPath, 0, nil
	}
	p, e := ParseDeltaPointer(raw)
	if e != nil {
		return nil, "", 0, e
	}
	s, e := replay(ctx, p, l.Store, ordered)
	if e == nil {
		l.verified = string(raw)
	}
	return s, p.Base.Path, p.HeadSeq, e
}

func (l *GalleryDeltaLedger) Read(ctx context.Context) (GalleryState, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s, _, _, e := l.load(ctx)
	return s, e
}

func (l *GalleryDeltaLedger) publish(ctx context.Context, path string, b []byte, head any, extra func() error, attempt func()) error {
	guard := func() error {
		if l.BeforePublish != nil {
			if err := l.BeforePublish(); err != nil {
				return err
			}
		}
		if extra != nil {
			if err := extra(); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if e := guard(); e != nil {
		return e
	}
	h := digest(b)
	sum := fmt.Sprintf("%x", sha1.Sum(b))
	// Only the first slot/frame PUT can cross the admission boundary.
	// Legacy stores cannot distinguish preflight failure from a lost reply.
	var err error
	if store, ok := l.Store.(interface {
		PutBytesAtomicWithAttempt(context.Context, string, []byte, string, func()) error
	}); ok && attempt != nil {
		err = store.PutBytesAtomicWithAttempt(ctx, path, b, sum, attempt)
	} else {
		if attempt != nil {
			attempt()
		}
		err = l.Store.PutBytesAtomic(ctx, path, b, sum)
	}
	if err != nil {
		return err
	}
	if _, e := verified(ctx, l.Store, path, len(b), h); e != nil {
		return e
	}
	if e := guard(); e != nil {
		return e
	}
	raw, err := json.Marshal(head)
	if err != nil {
		return err
	}
	l.verified = ""
	if e := l.Store.PutJSONAtomic(ctx, GalleryHead, head); e != nil {
		return e
	}
	// Read the actual bytes, not a decoded/re-encoded or cached JSON view.
	got, err := l.Store.ReadBytes(ctx, GalleryHead, len(raw))
	if errors.Is(err, fs.ErrNotExist) {
		return ErrDelta
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(got, raw) {
		return ErrDelta
	}
	if _, ok := head.(DeltaPointer); ok {
		l.verified = string(raw)
	}
	return nil
}

func (l *GalleryDeltaLedger) commit(ctx context.Context, plan Plan, e error) (DeltaPointer, error) {
	if e != nil {
		return DeltaPointer{}, e
	}
	if e = l.publish(ctx, plan.Path, plan.Bytes, plan.Pointer, nil, nil); e != nil {
		return DeltaPointer{}, e
	}
	return plan.Pointer, nil
}

func (l *GalleryDeltaLedger) Initialize(ctx context.Context, s GalleryState) (DeltaPointer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, e := l.head(ctx); !errors.Is(e, fs.ErrNotExist) {
		if e == nil {
			e = ErrDelta
		}
		return DeltaPointer{}, e
	}
	plan, e := EncodeBase(s, "", 0, l.Clock())
	return l.commit(ctx, plan, e)
}

func (l *GalleryDeltaLedger) Append(ctx context.Context, ops []Operation) (DeltaPointer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, e := l.head(ctx)
	if e != nil {
		return DeltaPointer{}, e
	}
	p, e := ParseDeltaPointer(raw)
	if e != nil {
		return DeltaPointer{}, e
	}
	if l.verified != string(raw) {
		l.verified = ""
		if _, e = ReplayGallery(ctx, p, l.Store); e != nil {
			return DeltaPointer{}, e
		}
	}
	plan, e := EncodeDelta(p, ops, l.Clock())
	return l.commit(ctx, plan, e)
}

func (l *GalleryDeltaLedger) Compact(ctx context.Context) (DeltaPointer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ordered orderedReplay
	s, path, seq, e := l.readOrdered(ctx, &ordered)
	if e != nil {
		return DeltaPointer{}, e
	}
	raw, e := ordered.encode()
	if e != nil || !shape(s) {
		return DeltaPointer{}, ErrDelta
	}
	plan, e := basePlan(raw, s, path, seq, l.Clock())
	return l.commit(ctx, plan, e)
}

func (l *GalleryDeltaLedger) RollbackToLegacy(ctx context.Context) (LegacyPointer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ordered orderedReplay
	s, path, _, e := l.readOrdered(ctx, &ordered)
	if e != nil {
		return LegacyPointer{}, e
	}
	if !shape(s) {
		return LegacyPointer{}, ErrDelta
	}
	raw, e := ordered.encode()
	if e != nil {
		return LegacyPointer{}, e
	}
	b, e := compress(raw, maxBase)
	if e != nil {
		return LegacyPointer{}, e
	}
	c, _ := counters(s)
	p := LegacyPointer{LegacyFormat, opposite(path), digest(b), len(raw), len(b), len(obj(s["items"])), c.Tag}
	return p, l.publish(ctx, p.GZPath, b, p, nil, nil)
}
