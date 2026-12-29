package micloudsync

import (
	"context"
	"encoding/json"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

func (h *Handler) withPartitions(ctx context.Context, ns string, run func(obj) (Response, bool)) Response {
	if !h.Policy.allowed(ns) {
		return refused(503)
	}
	r := state.With(ctx, h.Store, "sync/"+ns+"-v2.json", obj{"partitions": obj{}, "cursors": obj{}}, func(doc obj) (Response, bool) {
		if !h.Policy.allowed(ns) {
			return refused(503), false
		}
		result, dirty := run(doc)
		if !h.Policy.allowed(ns) {
			return refused(503), false
		}
		return result, dirty
	})
	if r.StatusCode != 200 && r.Body["reason"] == nil {
		return refused(r.StatusCode)
	}
	return r
}

func bucketFor(doc obj, key string) obj {
	parts := state.Map(doc["partitions"])
	shape := obj{"tagCounter": 0, "entries": obj{}}
	if !state.Has(parts, key) {
		parts[key] = shape
		return shape
	}
	b := state.Map(parts[key])
	if !state.Valid(b, shape) {
		return nil
	}
	return b
}

func tag(v any) (int64, bool) {
	n := state.Int(v)
	return n, n >= 0 && state.Text(n) == state.Text(v)
}

func cursor(doc obj, partition string) (int64, bool) {
	v, ok := state.Map(doc["cursors"])[partition]
	if !ok {
		return 0, true
	}
	return tag(v)
}

// Acknowledge is a trusted delivery callback; never advance on a GET.
func (h *Handler) Acknowledge(ctx context.Context, store, table, bindID string, acknowledgedTag any) Response {
	if !h.Policy.allowed(store) {
		return refused(503)
	}
	key, code := h.Policy.partition(store, table, bindID, "")
	if code != 0 {
		return refused(code)
	}
	return h.withPartitions(ctx, store, func(doc obj) (Response, bool) {
		b := bucketFor(doc, key)
		before, valid := cursor(doc, key)
		if b == nil || !valid {
			return refused(502), false
		}
		next, valid := tag(acknowledgedTag)
		if !valid {
			return refused(400), false
		}
		if next < before || next > state.Int(b["tagCounter"]) {
			return refused(409), false
		}
		state.Map(doc["cursors"])[key] = next
		return ok(obj{"syncTag": state.Text(next)}), next != before
	})
}

func project(row obj) obj {
	rec := state.Merge(state.Map(row["data"]), obj{"id": row["id"], "tag": state.Text(row["tag"]), "status": row["status"], "deleted": row["deleted"]})
	if state.Has(row, "parts") {
		rec["parts"] = row["parts"]
	}
	return rec
}

func validRow(row, bucket obj, key, partition string) bool {
	id, _ := row["id"].(string)
	deleted, ok := row["deleted"].(bool)
	return ok && numeric.MatchString(id) && key == partition+":"+id && state.Count(row["tag"]) && validRev(row["tag"], bucket) &&
		(deleted && row["status"] == "deleted" || !deleted && row["status"] == "normal" && state.Map(row["data"]) != nil)
}

func (h *Handler) read(ctx context.Context, doc obj, req request, p obj) Response {
	b := bucketFor(doc, req.partition)
	checkpoint, valid := cursor(doc, req.partition)
	if b == nil || !valid {
		return refused(502)
	}
	entries := state.Map(b["entries"])
	key := req.partition + ":" + req.id
	if req.id != "" {
		if !state.Has(entries, key) {
			return fail(404, "not found")
		}
		entries = obj{key: entries[key]}
	}
	projected := obj{}
	for k, v := range entries {
		row := state.Map(v)
		if !validRow(row, b, k, req.partition) {
			return refused(502)
		}
		projected[k] = project(row)
	}
	var result Response
	var rows []obj
	if req.id != "" {
		rows = []obj{state.Map(projected[key])}
		result = ok(obj{"entry": rows[0]})
	} else {
		if p["syncTag"] == nil {
			p = state.Merge(p, obj{"syncTag": checkpoint})
		}
		result = pull(projected, p)
		rows = state.Map(result.Body["data"])["entries"].([]obj)
	}
	if req.table == "mms" {
		for _, r := range rows {
			if r["deleted"] == true {
				continue
			}
			if code := h.proveParts(ctx, state.Array(r["parts"]), nil); code != 0 {
				return refused(code)
			}
		}
	}
	return result
}

func sameJSON(a, b obj) bool {
	x, e := json.Marshal(a)
	if e != nil {
		return false
	}
	y, e := json.Marshal(b)
	return e == nil && string(x) == string(y)
}

func (h *Handler) write(ctx context.Context, doc obj, requests []request, batch bool) (Response, bool) {
	b := bucketFor(doc, requests[0].partition)
	if b == nil {
		return refused(502), false
	}
	entries := state.Map(b["entries"])
	list := []obj{}
	var result Response
	var staged []parts
	dirty := false
	for _, req := range requests {
		if !numeric.MatchString(req.id) {
			return refused(400), false
		}
		if !req.edit && req.tag == "" {
			req.tag = "0"
		}
		base, valid := tag(req.tag)
		if !valid {
			return refused(400), false
		}
		if req.edit != (base > 0) {
			return refused(409), false
		}
		row := obj{"id": req.id, "baseTag": base, "deleted": req.deleting, "status": "normal"}
		if req.deleting {
			row["status"] = "deleted"
		} else {
			if _, e := json.Marshal(req.data); e != nil {
				return refused(400), false
			}
			row["data"] = req.data
		}
		if req.table == "mms" && !req.deleting {
			part, code := validateParts(state.Array(req.parts))
			if code != 0 {
				return refused(code), false
			}
			staged = append(staged, part)
			row["parts"] = part.manifest
		} else if req.hasParts {
			return refused(400), false
		}
		key := req.partition + ":" + req.id
		replay := false
		if state.Has(entries, key) {
			prev := state.Map(entries[key])
			if !validRow(prev, b, key, req.partition) {
				return refused(502), false
			}
			row["tag"] = prev["tag"]
			replay = sameJSON(prev, row)
			if !replay && (prev["deleted"] == true || state.Int(prev["tag"]) != base) {
				return refused(409), false
			}
		} else if req.edit {
			return refused(404), false
		}
		if !replay {
			next := state.Int(b["tagCounter"]) + 1
			if next > state.MaxSafe {
				return refused(502), false
			}
			row["tag"], b["tagCounter"], entries[key] = next, next, row
			dirty = true
		}
		result = outcome(project(row), req.ckey, req.omit)
		list = append(list, result.Body)
	}
	for _, part := range staged {
		if code := h.proveParts(ctx, part.manifest, part.data); code != 0 {
			return refused(code), false
		}
	}
	if batch {
		result = ok(obj{"list": list, "serverTime": time.Now().UnixMilli()})
	}
	return result, dirty
}
