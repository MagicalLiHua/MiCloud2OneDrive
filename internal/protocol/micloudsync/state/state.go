// Package state implements the shared per-document queue and wire helpers.
package state

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/huali/m2od/internal/provider"
)

type M = map[string]any
type Response struct {
	StatusCode int
	Body       M
}

func OK(data M) Response { return Response{200, M{"result": "ok", "code": 0, "data": data}} }

func Error(code int, desc string) Response {
	return Response{code, M{"result": "error", "code": code, "description": desc}}
}

func Invalid() Response { return Error(400, "invalid request") }

func Corrupt() Response { return Error(502, "INVALID_SYNC_STATE") }

func Failed(e *provider.Error) Response {
	code := e.Status
	if code < 400 || code > 599 {
		code = 502
	}
	return Error(code, "STORAGE_UNAVAILABLE")
}

// Shared across handler instances; release idle keys so untrusted namespace
// churn cannot grow the lock table. Distinct documents can proceed in parallel.
type queue struct {
	token chan struct{}
	refs  int
}

var mu sync.Mutex

type document struct {
	store provider.StorageProvider
	path  string
}

var queues = map[document]*queue{}

func acquire(ctx context.Context, store provider.StorageProvider, path string) func() {
	// Most providers are pointers. For non-comparable value providers use
	// the conservative path-only lock rather than hashing a slice or map.
	if !reflect.ValueOf(store).Comparable() {
		store = nil
	}
	key := document{store, path}
	mu.Lock()
	q := queues[key]
	if q == nil {
		q = &queue{token: make(chan struct{}, 1)}
		queues[key] = q
	}
	q.refs++
	mu.Unlock()
	drop := func() {
		mu.Lock()
		defer mu.Unlock()
		q.refs--
		if q.refs == 0 {
			delete(queues, key)
		}
	}
	select {
	case q.token <- struct{}{}:
		return func() { <-q.token; drop() }
	case <-ctx.Done():
		drop()
		return nil
	}
}

// With holds the document lock from before GetJSON through publication.
// The callback receives a fresh snapshot; only a successful dirty result saves.
func With(ctx context.Context, p provider.StorageProvider, path string, initial M, run func(M) (Response, bool)) Response {
	if p == nil || ctx.Err() != nil {
		return Error(503, "STORAGE_UNAVAILABLE")
	}
	release := acquire(ctx, p, path)
	if release == nil {
		return Error(503, "STORAGE_UNAVAILABLE")
	}
	defer release()
	var doc M
	found, e := p.GetJSON(ctx, path, &doc)
	if e != nil {
		return Failed(e)
	}
	if !found {
		doc = initial
	} else if !Valid(doc, initial) {
		return Corrupt()
	}
	r, dirty := run(doc)
	if dirty && r.StatusCode == 200 {
		if e := p.PutJSONAtomic(ctx, path, doc); e != nil {
			return Failed(e)
		}
	}
	return r
}

func Valid(doc, shape M) bool {
	for k, v := range shape {
		if _, obj := v.(M); obj {
			if Map(doc[k]) == nil {
				return false
			}
		} else if !Count(doc[k]) {
			return false
		}
	}
	return true
}

func Map(v any) M { m, _ := v.(M); return m }

func Has(m M, k string) bool { _, ok := m[k]; return ok }

func Merge(ms ...M) M {
	out := M{}
	for _, m := range ms {
		maps.Copy(out, m)
	}
	return out
}

func Decode(v any) any {
	if s, ok := v.(string); ok {
		var out any
		if json.Unmarshal([]byte(s), &out) != nil {
			return nil
		}
		return out
	}
	return v
}

func Object(v any) M {
	m := Map(Decode(v))
	if Has(m, "__proto__") {
		return nil
	}
	return m
}

func Array(v any) []any {
	switch a := v.(type) {
	case []any:
		return a
	case []M:
		return asAny(a)
	case []int:
		return asAny(a)
	case []int64:
		return asAny(a)
	case []string:
		return asAny(a)
	}
	return nil
}

func asAny[T any](a []T) []any {
	out := make([]any, len(a))
	for i, v := range a {
		out[i] = v
	}
	return out
}

func Batch(v any) []M {
	a := Array(Decode(v))
	if a == nil {
		return nil
	}
	out := make([]M, len(a))
	for i, v := range a {
		if Map(v) == nil || Has(Map(v), "__proto__") {
			return nil
		}
		out[i] = Map(v)
	}
	return out
}

func Unpack(m M) M {
	if Has(m, "__proto__") {
		return nil
	}
	if !Has(m, "params") {
		return Merge(m)
	}
	inner := Object(m["params"])
	if inner == nil {
		return nil
	}
	outer := maps.Clone(m)
	delete(outer, "params")
	return Merge(inner, outer)
}

func First(values ...any) any {
	for _, v := range values {
		if v != nil && v != "" {
			return v
		}
	}
	return nil
}

func Text(v any) string {
	switch n := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case string:
		return n
	case int, int32, int64, uint, uint64, float32, json.Number:
		return fmt.Sprint(n)
	}
	return ""
}

const MaxSafe = 1<<53 - 1

func Number(v any) (float64, bool) {
	n, e := strconv.ParseFloat(Text(v), 64)
	return n, e == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && math.Abs(n) <= MaxSafe
}

func Int(v any) int64 {
	n, ok := Number(v)
	if !ok {
		return 0
	}
	return int64(n)
}

func Count(v any) bool {
	if _, s := v.(string); s {
		return false
	}
	n, ok := Number(v)
	return ok && n >= 0 && n == math.Trunc(n)
}

func ID(v any) string {
	s := Text(v)
	switch s {
	case "__proto__", "constructor", "toString", "toLocaleString", "valueOf", "hasOwnProperty", "isPrototypeOf", "propertyIsEnumerable", "__defineGetter__", "__defineSetter__", "__lookupGetter__", "__lookupSetter__":
		return ""
	}
	if strings.TrimSpace(s) == "" || strings.Contains(s, "/") {
		return ""
	}
	return s
}

// Stale distinguishes a missing revision (optional) from an explicit null.
func Stale(current M, key string, sources ...M) bool {
	for _, src := range sources {
		if v, exists := src[key]; exists && v != "" && (v == nil || Text(v) != Text(current[key])) {
			return true
		}
	}
	return false
}

func Page(rows M, tag string, afterRaw, limitRaw any, include func(M) bool) ([]M, bool, string) {
	after, limit := Int(afterRaw), Int(limitRaw)
	if limit == 0 {
		limit = 100
	}
	limit = max(1, min(200, limit))
	list := []M{}
	for _, v := range rows {
		r := Map(v)
		if r != nil && Int(r[tag]) > after && (include == nil || include(r)) {
			list = append(list, r)
		}
	}
	slices.SortFunc(list, func(a, b M) int { return cmp.Compare(Int(a[tag]), Int(b[tag])) })
	last := int64(len(list)) <= limit
	if !last {
		list = list[:limit]
	}
	next := Text(after)
	if len(list) > 0 {
		next = Text(list[len(list)-1][tag])
	}
	return list, last, next
}

// Upload and Blob are shared by the KSS adapters. Commit must verify the
// upload receipt and its original scope, including on idempotent retries.
type Upload struct {
	Scope, SHA1, PackageName, FilePath string
	Size                               int64
}

type Blob struct {
	FileID, SHA1, MD5 string
	Size              int64
}

type Session struct {
	UploadID     string
	Deduplicated bool
	Blob         Blob
}

type Uploader interface {
	CreateUploadSession(context.Context, Upload) (Session, error)
	CommitUpload(ctx context.Context, uploadID string, meta any, scope string) (Blob, error)
}
