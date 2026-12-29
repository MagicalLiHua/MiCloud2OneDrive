// Package pdc implements the v4.1 and open PDC record and asset routes.
package pdc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type Response = state.Response
type obj = map[string]any
type Handler struct {
	Store provider.StorageProvider
	Blobs *ledger.BlobEngine
	once  sync.Once
	key   [32]byte
}

type Engine = Handler

func NewEngine(s provider.StorageProvider, b *ledger.BlobEngine) *Engine {
	return &Handler{Store: s, Blobs: b}
}

var route = regexp.MustCompile(`^/mic/(?:pdc/v4\.1|open/pdc)/apps/([^/]+)/spaces/([^/]+)/records(?:/([^/]+))?(?:/([^/]+))?(?:/([^/]+))?$`)
var batchRoute = regexp.MustCompile(`^/(?:mic/(?:pdc/v4\.1|open/pdc)/apps/([^/]+)/spaces/([^/]+)/)?records(?:/([^/]+)(?:/(delete|update))?)?$`)
var segment = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

func valid(v string) bool { return v != "." && v != ".." && segment.MatchString(v) }
func fail(code int, msg string) Response {
	r := state.Error(code, msg)
	r.Body["data"] = obj{}
	return r
}

func text(v ...any) string { return state.Text(state.First(v...)) }
func (h *Handler) Handle(ctx context.Context, method, pathname string, query url.Values, params obj, origin string) (Response, bool) {
	m := route.FindStringSubmatch(pathname)
	if m == nil {
		return Response{}, false
	}
	app, space, id, action, sub := m[1], m[2], m[3], m[4], m[5]
	if !valid(app) || !valid(space) || config.IsExcludedPackage(strings.ToLower(app)) {
		return state.Invalid(), true
	}
	rel := "pdc/" + app + "/" + space + "/state.json"
	p := state.Unpack(params)
	if p == nil {
		return state.Invalid(), true
	}
	if v, ok := p["data"]; ok {
		data := state.Object(v)
		if data == nil {
			return state.Invalid(), true
		}
		p = state.Merge(p, data)
	}
	if id == "assets" {
		return h.assets(ctx, method, action, sub, "pdc:"+app+":"+space, p, origin)
	}
	get, post := method == "GET", method == "POST"
	if sub != "" ||
		!(get && (action == "" ||
			action == "children") ||
			post && (id == "" ||
				id == "batch" && action == "" ||
				action == "update" ||
				action == "delete")) {
		return Response{}, false
	}
	return state.With(ctx, h.Store, rel, obj{"watermark": 0, "records": obj{}}, func(doc obj) (Response, bool) {
		rows := state.Map(doc["records"])
		for _, v := range rows {
			if state.Map(v) == nil {
				return state.Corrupt(), false
			}
		}
		switch {
		case get && (id == "index" && action == "" || action == "children"):
			return h.list(doc, rel, query, id, action == "children"), false
		case get && id == "":
			return feed(doc, query), false
		case get:
			if state.ID(id) == "" {
				return state.Invalid(), false
			}
			rec := state.Map(rows[id])
			if rec == nil {
				return fail(404, "record not found"), false
			}
			row := format(rec)
			return state.OK(state.Merge(row, obj{"record": row})), false
		case id == "batch" && action == "":
			return batch(doc, p, app, space)
		default:
			r := apply(doc, p, id, action)
			return r, r.StatusCode == 200
		}
	}), true
}

func format(rec obj) obj {
	ts := state.First(rec["updatedAt"], time.Now().UnixMilli())
	a := state.Array(rec["assetList"])
	if a == nil {
		a = []any{}
	}
	c := rec["contentJson"]
	if c == nil {
		c = obj{}
	}
	return obj{
		"id":               rec["id"],
		"uniqueKey":        fallback(rec["uniqueKey"]),
		"parentId":         fallback(rec["parentId"]),
		"type":             state.First(rec["type"], "record"),
		"eTag":             state.Int(state.First(rec["eTag"], rec["watermark"], 1)),
		"watermark":        state.Int(state.First(rec["watermark"], rec["eTag"], 1)),
		"creationTime":     state.First(rec["creationTime"], ts),
		"modificationTime": state.First(rec["modificationTime"], ts),
		"status":           state.First(rec["status"], "normal"),
		"contentJson":      c,
		"assetList":        a,
	}
}

func apply(doc, p obj, target, action string) Response {
	rec := p
	if v, ok := p["record"]; ok {
		rec = state.Object(v)
	} else if v, ok := p["entity"]; ok {
		rec = state.Object(v)
	}
	del := action == "delete" || rec["status"] == "deleted"
	if rec == nil ||
		!del && !state.Has(rec, "contentJson") && !state.Has(rec, "assetList") && !state.Has(rec, "uniqueKey") && !state.Has(rec, "parentId") {
		return state.Invalid()
	}
	if target != "" && rec["id"] != nil && rec["id"] != "" && state.Text(rec["id"]) != target {
		return state.Invalid()
	}
	var content obj
	var assets []any
	if v, ok := rec["contentJson"]; ok {
		content = state.Object(v)
		if content == nil {
			return state.Invalid()
		}
	}
	if v, ok := rec["assetList"]; ok {
		assets = state.Array(v)
		if assets == nil {
			return state.Invalid()
		}
	}
	id := target
	if id == "" {
		if rec["id"] == nil || rec["id"] == "" {
			var b [8]byte
			rand.Read(b[:])
			id = "rec_" + hex.EncodeToString(b[:])
		} else {
			id = state.ID(rec["id"])
		}
	}
	if state.ID(id) == "" {
		return state.Invalid()
	}
	rows := state.Map(doc["records"])
	prev := state.Map(rows[id])
	if prev != nil {
		for _, m := range []obj{p, rec} {
			if v, ok := m["eTag"]; ok && (v == nil || v != "" && state.Text(v) != state.Text(prev["eTag"])) {
				row := format(prev)
				r := fail(409, "eTag mismatch")
				r.Body["result"] = "conflict"
				r.Body["data"] = state.Merge(row, obj{"conflictType": "eTag", "conflictRecord": row})
				return r
			}
		}
	} else if del || action == "update" {
		return fail(404, "record not found")
	}
	wm := state.Int(doc["watermark"]) + 1
	if wm > ledger.MaxSafeInteger {
		return state.Corrupt()
	}
	now := time.Now().UnixMilli()
	next := obj{
		"id":               id,
		"type":             state.First(rec["type"], p["type"], prev["type"], "record"),
		"eTag":             wm,
		"watermark":        wm,
		"creationTime":     state.First(prev["creationTime"], now),
		"modificationTime": now,
		"status":           "normal",
		"contentJson":      prev["contentJson"],
		"assetList":        prev["assetList"],
	}
	for _, k := range []string{"uniqueKey", "parentId"} {
		next[k] = rec[k]
		if next[k] == nil {
			next[k] = prev[k]
		}
	}
	if del {
		next["status"] = "deleted"
	} else {
		if content != nil {
			next["contentJson"] = content
		}
		if assets != nil {
			next["assetList"] = assets
		}
	}
	next = format(next)
	doc["watermark"] = wm
	rows[id] = next
	r := state.OK(state.Merge(next, obj{"record": next, "conflictType": "none"}))
	r.Body["description"] = "成功"
	return r
}

func batch(doc, p obj, app, space string) (Response, bool) {
	raw, nested := p["batchContent"]
	if !nested {
		raw = p["records"]
	}
	items := state.Batch(raw)
	if items == nil {
		return state.Invalid(), false
	}
	list, records := []obj{}, []obj{}
	for _, item := range items {
		var id, mode string
		if nested {
			m := batchRoute.FindStringSubmatch(text(item["path"]))
			if m == nil || m[1] != "" && (m[1] != app || m[2] != space) {
				return state.Invalid(), false
			}
			if m[3] != "" {
				var e error
				id, e = url.PathUnescape(m[3])
				if e != nil || !utf8.ValidString(id) || id == "batch" || id == "assets" || id == "index" {
					return state.Invalid(), false
				}
				mode = text(m[4], "update")
			}
		}
		input := state.Unpack(item)
		if input == nil {
			return state.Invalid(), false
		}
		r := apply(doc, input, id, mode)
		if r.StatusCode == 400 || r.StatusCode >= 500 {
			return r, false
		}
		if c, ok := input["ckey"]; ok {
			r.Body["ckey"] = c
		}
		if r.StatusCode == 200 {
			records = append(records, state.Map(state.Map(r.Body["data"])["record"]))
		}
		list = append(list, r.Body)
	}
	return state.OK(obj{
		"list":      list,
		"records":   records,
		"watermark": doc["watermark"],
		"syncToken": text(doc["watermark"]),
	}), len(records) > 0
}

func fallback(v any) any {
	if v == nil {
		return ""
	}
	return v
}
