// Package notes handles Notes v3, Todo v1 and local note attachments.
package notes

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type Response = state.Response
type obj = map[string]any

type MediaChecker interface {
	CheckNotes(context.Context, []map[string]any) error
	CheckTodo(context.Context, map[string]any) error
}

type Handler struct {
	Store provider.StorageProvider
	Media MediaChecker
}

const noteBase = "/mic/note/v3/user"
const todoBase = "/mic/todo/v1/user"

func ok(data obj) Response { r := state.OK(data); r.Body["description"] = "成功"; return r }

func (h *Handler) Handle(ctx context.Context, method, pathname string, p obj, origin string) (Response, bool) {
	for _, base := range []string{noteBase, todoBase} {
		if pathname != base && !strings.HasPrefix(pathname, base+"/") {
			continue
		}
		sub := strings.TrimPrefix(pathname, base)
		params := state.Unpack(p)
		if params == nil {
			return state.Invalid(), true
		}
		if base == todoBase {
			return state.With(ctx, h.Store, "notes/todo-state.json", obj{"eTagCounter": 0, "idCounter": 400000, "records": obj{}}, func(doc obj) (Response, bool) {
				return h.todo(ctx, method, sub, params, doc)
			}), true
		}
		return state.With(ctx, h.Store, "notes/state.json", obj{"tagCounter": 0, "idCounter": 300000, "entries": obj{}}, func(doc obj) (Response, bool) {
			return h.notes(ctx, method, sub, params, doc)
		}), true
	}
	return Response{}, false
}

var noteRoute = regexp.MustCompile(`^/(note|folder|full)(?:/([^/]+)(?:/(delete|restore))?)?$`)

func matchNote(path string) []string {
	m := noteRoute.FindStringSubmatch(path)
	if m == nil || (m[1] == "full") != (m[3] == "delete") || m[3] == "restore" && m[1] != "folder" {
		return nil
	}
	return m
}

func (h *Handler) notes(ctx context.Context, method, sub string, p, doc obj) (Response, bool) {
	entries := state.Map(doc["entries"])
	if method == "GET" && sub == "/full" {
		rows, last, next := state.Page(entries, "tag", p["syncTag"], p["limit"], nil)
		return ok(obj{"entries": rows, "lastPage": last, "syncTag": next, "syncExtraInfo": ""}), false
	}
	if sub == "/upgrade" || sub == "/full/upgrade" {
		return ok(obj{"entries": []any{}, "lastPage": true, "syncTag": state.Text(state.First(p["syncTag"], doc["tagCounter"])), "syncExtraInfo": ""}), false
	}
	batch := sub == "/full/batch"
	if method != "POST" || !batch && matchNote(sub) == nil {
		return state.Error(404, "unknown notes route"), false
	}
	items := []obj{p}
	if batch {
		items = state.Batch(p["batchContent"])
		if items == nil {
			return state.Invalid(), false
		}
	}
	list := []obj{}
	changed := map[string]bool{}
	var result Response
	for _, item := range items {
		path := sub
		body := item
		if batch {
			path = strings.TrimPrefix(state.Text(state.First(item["path"], "/note")), noteBase)
			body = state.Unpack(item)
		}
		m := matchNote(path)
		if m == nil || body == nil {
			return state.Invalid(), false
		}
		result = applyNote(doc, m, body)
		if result.StatusCode == 400 || result.StatusCode >= 500 {
			return result, false
		}
		if result.StatusCode == 200 {
			changed[state.Text(state.Map(result.Body["data"])["id"])] = true
		}
		list = append(list, result.Body)
	}
	if len(changed) > 0 && h.Media != nil {
		final := make([]obj, 0, len(changed))
		for id := range changed {
			final = append(final, state.Map(entries[id]))
		}
		if e := h.Media.CheckNotes(ctx, final); e != nil {
			return mediaFailure(e), false
		}
	}
	if batch {
		result = ok(obj{"list": list})
	}
	return result, len(changed) > 0
}

func stamp(v any, now int64) int64 {
	if n := state.Int(v); n != 0 {
		return n
	}
	return now
}

func applyNote(doc obj, m []string, p obj) Response {
	kind, id, op := m[1], m[2], m[3]
	ckey := p["ckey"]
	if ckey == nil {
		ckey = ""
	}
	raw := p["entry"]
	if raw == nil {
		raw = p["entity"]
	}
	patch := obj{}
	if raw != nil {
		parsed := state.Object(raw)
		if parsed == nil {
			return state.Invalid()
		}
		patch = state.Merge(parsed)
		if x := patch["extraInfo"]; state.Map(x) != nil || state.Array(x) != nil {
			b, e := json.Marshal(x)
			if e != nil {
				return state.Invalid()
			}
			patch["extraInfo"] = string(b)
		}
	}
	if op == "" && len(patch) == 0 {
		return state.Invalid()
	}
	entries := state.Map(doc["entries"])
	now := time.Now().UnixMilli()
	var rec obj
	if id != "" {
		if state.ID(id) == "" {
			return state.Invalid()
		}
		prev := state.Map(entries[id])
		if prev == nil {
			r := state.Error(404, "not found")
			r.Body["ckey"] = ckey
			return r
		}
		if op == "" && prev["type"] != nil && prev["type"] != kind {
			return state.Invalid()
		}
		if state.Stale(prev, "tag", p, patch) {
			r := state.Error(409, "conflict")
			r.Body["ckey"], r.Body["conflictEntry"], r.Body["data"] = ckey, prev, obj{"conflict": true, "conflictEntry": prev}
			return r
		}
		if op != "" {
			if op == "restore" && prev["type"] != "folder" {
				return state.Invalid()
			}
			rec = state.Merge(prev, obj{"status": "normal", "modifyDate": now})
			if op == "delete" {
				rec["status"] = "deleted"
			}
		} else {
			rec = state.Merge(prev, patch, obj{"id": prev["id"], "type": kind, "status": state.First(patch["status"], "normal"), "modifyDate": stamp(patch["modifyDate"], now)})
		}
	} else {
		next := state.Int(doc["idCounter"]) + 1
		id = state.Text(next)
		if next > state.MaxSafe || state.Has(entries, id) {
			return state.Invalid()
		}
		doc["idCounter"] = next
		if patch["type"] == "folder" {
			kind = "folder"
		}
		rec = state.Merge(obj{"colorId": 0, "alertTag": 0, "extraInfo": "{}"}, patch, obj{"id": next, "type": kind, "status": state.First(patch["status"], "normal"), "createDate": stamp(patch["createDate"], now), "modifyDate": stamp(patch["modifyDate"], now)})
	}
	if rec["type"] == "note" && rec["status"] != "deleted" && state.Has(rec, "setting") {
		setting := state.Object(rec["setting"])
		if setting == nil {
			return state.Invalid()
		}
		rec["setting"] = setting
	}
	tag := state.Int(doc["tagCounter"]) + 1
	if tag > state.MaxSafe {
		return state.Corrupt()
	}
	doc["tagCounter"], rec["tag"] = tag, state.Text(tag)
	entries[id] = rec
	r := ok(obj{"id": rec["id"], "tag": rec["tag"], "entry": rec})
	r.Body["ckey"] = ckey
	return r
}
