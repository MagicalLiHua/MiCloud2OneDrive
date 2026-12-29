package notes

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

var todoRoute = regexp.MustCompile(`^/records(?:/([^/]+)(?:/(update|delete))?)?$`)

func todoRecord(p obj, deleting bool, currentType any) obj {
	raw := p
	switch {
	case state.Has(p, "record"):
		raw = state.Object(p["record"])
	case state.Has(p, "entity"):
		raw = state.Object(p["entity"])
	case state.Map(p["content"]) != nil || state.Array(p["content"]) != nil || strings.HasPrefix(strings.TrimSpace(state.Text(p["content"])), "{"):
		raw = state.Object(p["content"])
	}
	if raw == nil || !deleting && len(raw) == 0 {
		return nil
	}
	rec := state.Merge(raw)
	if !deleting && rec["status"] != "deleted" && state.Has(rec, "contentJson") {
		content := state.Object(rec["contentJson"])
		if content == nil {
			return nil
		}
		if state.Has(content, "entity") {
			entity := state.Object(content["entity"])
			if entity == nil {
				return nil
			}
			content = state.Merge(content, obj{"entity": entity})
		} else if state.First(rec["type"], currentType) == "entity" {
			content = obj{"entity": content}
		}
		rec["contentJson"] = content
	}
	return rec
}

func todoConflict(rec obj) Response {
	r := state.Error(409, "eTag mismatch")
	r.Body["result"] = "conflict"
	r.Body["data"] = state.Merge(rec, obj{"conflictType": "eTag", "conflictRecord": rec})
	return r
}

func emptySort() obj {
	return obj{"id": "0", "type": "sort", "status": "normal", "eTag": 0, "watermark": 0, "contentJson": obj{"sort": obj{"orders": []any{}, "eTag": 0}}, "assetList": []any{}}
}

func updateSort(prev, raw obj, rev int64) (obj, Response) {
	if raw["type"] != "sort" {
		return nil, state.Invalid()
	}
	sort := state.Object(raw["contentJson"])
	if state.Has(sort, "sort") {
		sort = state.Object(sort["sort"])
	}
	orders := state.Array(sort["orders"])
	if orders == nil || !state.Count(sort["eTag"]) {
		return nil, state.Invalid()
	}
	for _, n := range orders {
		if !state.Count(n) || state.Int(n) <= 0 {
			return nil, state.Invalid()
		}
	}
	current := state.Map(state.Map(prev["contentJson"])["sort"])
	if !state.Count(current["eTag"]) || state.Int(current["eTag"]) != state.Int(sort["eTag"]) {
		return nil, todoConflict(prev)
	}
	return state.Merge(prev, obj{"id": "0", "type": "sort", "status": "normal", "contentJson": obj{"sort": obj{"orders": orders, "eTag": rev}}}), Response{}
}

func (h *Handler) todo(ctx context.Context, method, sub string, p, doc obj) (Response, bool) {
	records := state.Map(doc["records"])
	m := todoRoute.FindStringSubmatch(sub)
	if m == nil || method == "GET" && m[2] != "" || method == "POST" && m[1] != "" && m[2] == "" || method != "GET" && method != "POST" {
		return state.Error(404, "unknown todo route"), false
	}
	id, op := m[1], m[2]
	if id != "" && state.ID(id) == "" {
		return state.Invalid(), false
	}
	prev := state.Map(records[id])
	if prev == nil && id == "0" {
		prev = emptySort()
	}
	if id != "" && prev == nil {
		return state.Error(404, "todo not found"), false
	}
	if method == "GET" {
		if id != "" {
			return ok(state.Merge(prev, obj{"record": prev})), false
		}
		rows, last, next := state.Page(records, "eTag", state.First(p["syncToken"], p["sync_etag"], p["syncTag"]), p["limit"], nil)
		return ok(obj{"records": rows, "list": rows, "watermark": state.Int(next), "sync_etag": state.Int(next), "syncToken": next, "hasMore": !last, "lastPage": last}), false
	}
	deleting := op == "delete"
	raw := todoRecord(p, deleting, prev["type"])
	if raw == nil || deleting && id == "0" {
		return state.Invalid(), false
	}
	rev := state.Int(doc["eTagCounter"]) + 1
	if rev > state.MaxSafe {
		return state.Corrupt(), false
	}
	var rec obj
	switch {
	case id == "0":
		var r Response
		rec, r = updateSort(prev, raw, rev)
		if rec == nil {
			return r, false
		}
	case id == "":
		if raw["type"] == "sort" {
			return state.Invalid(), false
		}
		if v := raw["id"]; v != nil && v != "" {
			id = state.ID(v)
			n, e := strconv.ParseInt(id, 10, 64)
			_, str := v.(string)
			if e != nil || n < 100000000 || id != state.Text(n) || !str && !state.Count(v) {
				return state.Invalid(), false
			}
			if old := state.Map(records[id]); old != nil {
				return todoConflict(old), false
			}
		} else {
			n := max(100000000, state.Int(doc["idCounter"]))
			for {
				if n >= state.MaxSafe {
					return state.Invalid(), false
				}
				n++
				id = state.Text(n)
				if !state.Has(records, id) {
					break
				}
			}
			doc["idCounter"] = n
		}
		rec = raw
		rec["status"] = state.First(rec["status"], "normal")
		if rec["contentJson"] == nil {
			rec["contentJson"] = obj{}
		}
		if state.Array(rec["assetList"]) == nil {
			rec["assetList"] = []any{}
		}
		rec["create_time"] = stamp(rec["create_time"], time.Now().UnixMilli())
	default:
		if !deleting && raw["type"] == "sort" {
			return state.Invalid(), false
		}
		if state.Stale(prev, "eTag", raw, p) {
			return todoConflict(prev), false
		}
		if deleting {
			rec = state.Merge(prev, obj{"status": "deleted"})
		} else {
			rec = state.Merge(prev, raw)
		}
	}
	rec["id"], rec["eTag"], rec["watermark"] = id, rev, rev
	if id != "0" && rec["status"] != "deleted" && h.Media != nil {
		if e := h.Media.CheckTodo(ctx, rec); e != nil {
			return mediaFailure(e), false
		}
	}
	doc["eTagCounter"], records[id] = rev, rec
	return ok(state.Merge(rec, obj{"conflictType": "none", "record": rec})), true
}
