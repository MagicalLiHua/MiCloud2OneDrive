package appbackup

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/huali/m2od/internal/ledger"
)

var errOutbox = problem{502, "INVALID_CLEANUP_OUTBOX"}

type CleanupBatch struct {
	Pruned     []string `json:"prunedSnapshotIds"`
	Candidates []string `json:"candidateBlobs"`
}

func (b CleanupBatch) valid() bool {
	for _, s := range b.Pruned {
		if !digestRE.MatchString(s) {
			return false
		}
	}
	for _, s := range b.Candidates {
		if !shaRE.MatchString(s) {
			return false
		}
	}
	return true
}

type Enqueuer interface {
	Enqueue(context.Context, CleanupBatch) (int, error)
}

type ReplayResult struct {
	Replayed, Enqueued int
	Skipped            bool
}

func (h *Handler) ack(ctx context.Context, id string, b CleanupBatch) error {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	t, e := h.load(ctx)
	if e != nil {
		return e
	}
	current, ok := t.Outbox[id]
	if !ok {
		return nil
	}
	if !reflect.DeepEqual(current, b) {
		return errCAS
	}
	delete(t.Outbox, id)
	return t.save()
}

func (h *Handler) ReplayCleanupOutbox(ctx context.Context) (ReplayResult, error) {
	if h.CleanupQueue == nil {
		return ReplayResult{Skipped: true}, nil
	}
	catalogMu.Lock()
	t, e := h.load(ctx)
	catalogMu.Unlock()
	var result ReplayResult
	if e != nil {
		return result, e
	}
	for _, k := range names(t.Outbox) {
		b := t.Outbox[k]
		n, e := h.CleanupQueue.Enqueue(ctx, b)
		if e != nil {
			return result, e
		}
		if e = h.ack(ctx, k, b); e != nil {
			return result, e
		}
		result.Replayed++
		result.Enqueued += n
	}
	return result, nil
}

func (h *Handler) RemoveUnretainedManifest(ctx context.Context, id string) (bool, error) {
	if !digestRE.MatchString(id) {
		return false, problem{400, "INVALID_CLEANUP_ID"}
	}
	catalogMu.Lock()
	defer catalogMu.Unlock()
	t, e := h.load(ctx)
	if e != nil {
		return false, e
	}
	if t.raw == nil {
		return false, nil
	}
	for _, d := range t.Devices {
		refs, e := d.catalog(nil)
		if e != nil {
			return false, nil
		}
		for _, r := range refs {
			if !digestRE.MatchString(r.Snapshot) || r.Snapshot == id {
				return false, nil
			}
		}
	}
	s, ok := h.Store.(ManifestStore)
	if !ok {
		return false, nil
	}
	path := manifestPath(id)
	if e = s.RemoveManifest(ctx, path); e != nil {
		return false, e
	}
	var raw json.RawMessage
	found, err := h.Store.GetJSON(ctx, path, &raw)
	if err != nil {
		return false, err
	}
	return !found, nil
}

const CleanupPath = "appbackup/cleanup.json"

var queueMu, draining sync.Mutex
var ErrPermanent = errors.New("permanent manifest removal failure")
var errQueue = errors.New("INVALID_CLEANUP_ENTRY")

type entry struct {
	Kind        string `json:"kind"`
	ID          string `json:"id"`
	Failures    int    `json:"failures"`
	Permanent   int    `json:"permanentFailures"`
	Due         int64  `json:"nextDueAt"`
	Quarantined bool   `json:"quarantined"`
}

// JSON decoding into scalars normally treats missing fields and null as
// zero values. Never reset a quarantine or a lease on a torn document.
func required(raw []byte, fields ...string) bool {
	var row map[string]json.RawMessage
	if json.Unmarshal(raw, &row) != nil {
		return false
	}
	for _, k := range fields {
		v, ok := row[k]
		if !ok || string(v) == "null" {
			return false
		}
	}
	return true
}
func (v *entry) UnmarshalJSON(raw []byte) error {
	if !required(raw, "kind", "id", "failures", "permanentFailures", "nextDueAt", "quarantined") {
		return errQueue
	}
	type plain entry
	return json.Unmarshal(raw, (*plain)(v))
}

type queueDoc struct {
	Entries map[string]entry `json:"entries"`
}

type BackupCleanupQueue struct {
	Store               ledger.JSONStore
	Clock               func() int64
	RemoveManifest      func(context.Context, string) (bool, error)
	RetryMS, MaxRetryMS int64
	QuarantineAfter     int
}

func NewBackupCleanupQueue(store ledger.JSONStore, remove func(context.Context, string) (bool, error)) *BackupCleanupQueue {
	return &BackupCleanupQueue{store, func() int64 { return time.Now().UnixMilli() }, remove, 60000, 21600000, 3}
}

func validTime(n int64) bool { return n >= 0 && n <= ledger.MaxSafeInteger }
func (q *BackupCleanupQueue) update(ctx context.Context, fn func(map[string]entry) bool) error {
	queueMu.Lock()
	defer queueMu.Unlock()
	if q.Clock == nil || q.RetryMS <= 0 || q.MaxRetryMS < q.RetryMS || q.QuarantineAfter <= 0 {
		return errQueue
	}
	var d queueDoc
	ok, e := q.Store.GetJSON(ctx, CleanupPath, &d)
	if e != nil {
		return e
	}
	if !ok {
		d.Entries = map[string]entry{}
	}
	if d.Entries == nil {
		return errQueue
	}
	for k, v := range d.Entries {
		if k != v.Kind+":"+v.ID ||
			!(v.Kind == "manifest" && digestRE.MatchString(v.ID) ||
				v.Kind == "blob" && shaRE.MatchString(v.ID)) ||
			!validTime(v.Due) ||
			v.Failures < v.Permanent ||
			v.Permanent < 0 ||
			v.Failures >= ledger.MaxSafeInteger {
			return errQueue
		}
	}
	if fn(d.Entries) {
		for _, v := range d.Entries {
			if !validTime(v.Due) {
				return errQueue
			}
		}
		if e = q.Store.PutJSONAtomic(ctx, CleanupPath, d); e != nil {
			return e
		}
	}
	return nil
}

func (q *BackupCleanupQueue) Enqueue(ctx context.Context, b CleanupBatch) (int, error) {
	if !b.valid() {
		return 0, errQueue
	}
	n := 0
	e := q.update(ctx, func(entries map[string]entry) bool {
		now := q.Clock()
		add := func(kind string, ids []string) {
			for _, id := range ids {
				k := kind + ":" + id
				if _, ok := entries[k]; !ok {
					entries[k] = entry{Kind: kind, ID: id, Due: now}
					n++
				}
			}
		}
		add("manifest", b.Pruned)
		add("blob", b.Candidates)
		return n > 0
	})
	return n, e
}

func delay(retry, cap int64, n int) int64 {
	for ; n > 1 && retry < cap; n-- {
		if retry > cap/2 {
			return cap
		}
		retry *= 2
	}
	return min(retry, cap)
}

type DrainResult struct {
	Busy                           bool
	Removed, Deferred, Quarantined int
}

// Blob candidates remain held. No blob removal capability is accepted.
func (q *BackupCleanupQueue) Drain(ctx context.Context, limit int) (DrainResult, error) {
	var stats DrainResult
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if limit <= 0 {
		return stats, errQueue
	}
	if !draining.TryLock() {
		stats.Busy = true
		return stats, nil
	}
	defer draining.Unlock()
	var now int64
	var batch []entry
	e := q.update(ctx, func(entries map[string]entry) bool {
		now = q.Clock()
		for _, v := range entries {
			if !v.Quarantined && v.Due <= now {
				batch = append(batch, v)
			}
		}
		return false
	})
	if e != nil {
		return stats, e
	}
	if !validTime(now) {
		return stats, errQueue
	}
	sort.Slice(batch, func(i, j int) bool {
		a, b := batch[i], batch[j]
		if a.Due != b.Due {
			return a.Due < b.Due
		}
		if a.Kind != b.Kind {
			return a.Kind == "manifest"
		}
		return a.ID < b.ID
	})
	for _, v := range batch[:min(limit, len(batch))] {
		if e = ctx.Err(); e != nil {
			return stats, e
		}
		var removed bool
		var err error
		if v.Kind == "manifest" && q.RemoveManifest != nil {
			removed, err = q.RemoveManifest(ctx, v.ID)
			if e = ctx.Err(); e != nil {
				return stats, e
			}
		}
		e = q.update(ctx, func(entries map[string]entry) bool {
			k := v.Kind + ":" + v.ID
			if entries[k] != v {
				return false
			}
			if removed && err == nil {
				delete(entries, k)
				stats.Removed++
				return true
			}
			v.Failures++
			if errors.Is(err, ErrPermanent) {
				v.Permanent++
			}
			if v.Permanent >= q.QuarantineAfter {
				v.Quarantined = true
				stats.Quarantined++
			} else {
				v.Due = max(now, q.Clock()) + delay(q.RetryMS, q.MaxRetryMS, v.Failures)
				stats.Deferred++
			}
			entries[k] = v
			return true
		})
		if e != nil {
			return stats, e
		}
	}
	return stats, nil
}
