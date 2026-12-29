// Package micloudsync implements contacts, calls and messaging sync.
package micloudsync

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type obj = map[string]any
type Response = state.Response

type Handler struct {
	Store provider.StorageProvider
	// Legacy enables only unbound v1 JSON requests on standalone stores.
	// Never set it on native adapters. Scoped requests always require Policy.
	Legacy bool
	Policy *Policy
	Parts  PartReader
}

var roots = []struct {
	ns, kind string
	prefix   *regexp.Regexp
}{
	{"contacts", "contact", regexp.MustCompile(`^/mic/contact/v3/user`)},
	{"calllog", "calllog", regexp.MustCompile(`^/mic/phonecall/v[23]/user`)},
	{"sms", "sms", regexp.MustCompile(`^/mic/sms/v3(?:\.1)?/user`)},
}

var itemRoute = regexp.MustCompile(`^/(?:bindId/\d+/)?full(?:/([^/]+)(/delete)?)?$`)
var extraRoute = regexp.MustCompile(`^/(priaddr|stickythread)(?:/([^/]+)(/delete))?$`)
var batchRoute = regexp.MustCompile(`^/(?:bindId/\d+/)?(?:full/)?batch$`)
var unsupported = regexp.MustCompile(`^/(?:full/merge|setting)(?:/|$)`)

func ok(data obj) Response { r := state.OK(data); r.Body["description"] = "成功"; return r }

func fail(code int, msg string) Response {
	r := state.Error(code, msg)
	r.Body["reason"] = msg
	return r
}

func outcome(rec obj, ckey any, omit bool) Response {
	data := obj{"id": rec["id"], "tag": rec["tag"], "ckey": ckey}
	if !omit {
		data["entry"] = rec
	}
	r := ok(data)
	r.Body["ckey"] = ckey
	return r
}

func pull(entries, p obj) Response {
	rows, last, next := state.Page(entries, "tag", p["syncTag"], p["limit"], nil)
	return ok(obj{"entries": rows, "list": rows, "lastPage": last, "syncTag": next, "syncExtraInfo": "", "serverTime": time.Now().UnixMilli()})
}

func (h *Handler) Handle(ctx context.Context, method, pathname string, p obj, origin string) (Response, bool) {
	if strings.HasPrefix(pathname, "/mic/micard/v3/") || strings.HasPrefix(pathname, "/mic/card/v4.1/") {
		if method == "GET" {
			return ok(obj{"entries": []any{}, "list": []any{}, "lastPage": true, "syncTag": "0"}), true
		}
		return fail(404, "unknown card route"), true
	}
	for _, root := range roots {
		prefix := root.prefix.FindString(pathname)
		if prefix == "" {
			continue
		}
		sub := pathname[len(prefix):]
		if sub == "" {
			sub = "/"
		} else if !strings.HasPrefix(sub, "/") {
			continue
		}
		if root.kind != "contact" {
			r, legacy := h.guarded(ctx, method, sub, p, root.ns, root.prefix)
			if !legacy {
				return r, true
			}
		}
		if method == "POST" && unsupported.MatchString(sub) {
			return fail(501, "unsupported sync write"), true
		}
		return state.With(ctx, h.Store, "sync/"+root.ns+".json", obj{"tagCounter": 0, "idCounter": 500000, "entries": obj{}, "extras": obj{}}, func(doc obj) (Response, bool) {
			return legacySync(doc, method, sub, p, root.kind, root.prefix)
		}), true
	}
	return Response{}, false
}

func collection(doc obj, key string) obj {
	if key == "" {
		return doc
	}
	extras := state.Map(doc["extras"])
	initial := obj{"tagCounter": 0, "idCounter": 500000, "entries": obj{}}
	if !state.Has(extras, key) {
		initial["schema"] = 1
		extras[key] = initial
		return initial
	}
	part := state.Map(extras[key])
	if !state.Valid(part, initial) || !state.Count(part["schema"]) || state.Int(part["schema"]) != 1 {
		return nil
	}
	return part
}

func legacySync(doc obj, method, sub string, p obj, kind string, prefix *regexp.Regexp) (Response, bool) {
	body := state.Unpack(p)
	if body == nil {
		return state.Invalid(), false
	}
	full := itemRoute.FindStringSubmatch(sub)
	if method == "GET" {
		if sub == "/" || full != nil && full[1] == "" {
			return pull(state.Map(doc["entries"]), body), false
		}
		if kind == "sms" && (sub == "/priaddr" || sub == "/stickythread") {
			part := collection(doc, sub[1:])
			if part == nil {
				return state.Corrupt(), false
			}
			return pull(state.Map(part["entries"]), body), false
		}
	}
	if sub == "/upgrade" {
		return ok(obj{"entries": []any{}, "list": []any{}, "lastPage": true, "syncTag": state.Text(state.First(body["syncTag"], doc["tagCounter"])), "syncExtraInfo": "", "serverTime": time.Now().UnixMilli()}), false
	}
	if method == "POST" && batchRoute.MatchString(sub) {
		items := state.Batch(body["batchContent"])
		if items == nil {
			return state.Invalid(), false
		}
		dirty := false
		list := []obj{}
		for _, item := range items {
			path := prefix.ReplaceAllString(state.Text(state.First(item["path"], "/full")), "")
			if unsupported.MatchString(path) {
				return fail(501, "unsupported sync write"), false
			}
			fields := state.Unpack(item)
			if fields == nil {
				return state.Invalid(), false
			}
			r := apply(doc, path, fields, kind, true)
			if r.StatusCode == 400 || r.StatusCode >= 500 {
				return r, false
			}
			dirty = dirty || r.StatusCode == 200
			list = append(list, r.Body)
		}
		return ok(obj{"list": list, "serverTime": time.Now().UnixMilli()}), dirty
	}
	if method == "POST" && (full != nil || kind == "sms" && extraRoute.MatchString(sub)) {
		r := apply(doc, sub, body, kind, false)
		return r, r.StatusCode == 200
	}
	return fail(404, "unknown sync route"), false
}

func entryBody(body obj, sms bool) obj {
	for _, k := range []string{"entry", "entity", "data"} {
		if state.Has(body, k) {
			return state.Object(body[k])
		}
	}
	if sms && state.Map(body["content"]) != nil {
		return state.Object(body["content"])
	}
	fields := state.Merge(body)
	delete(fields, "path")
	delete(fields, "ckey")
	return fields
}

func validSide(raw obj) bool {
	s, ok := raw["recipients"].(string)
	return ok && strings.TrimSpace(s) != "" && state.Count(raw["date"])
}

func apply(doc obj, sub string, body obj, kind string, batch bool) Response {
	ckey := body["ckey"]
	if ckey == nil {
		ckey = ""
	}
	var extra, pathID string
	var deleting bool
	if m := extraRoute.FindStringSubmatch(sub); kind == "sms" && m != nil {
		extra, pathID, deleting = m[1], m[2], m[3] != ""
	} else if m := itemRoute.FindStringSubmatch(sub); m != nil && m[1] != "batch" && m[1] != "merge" && m[1] != "upgrade" {
		pathID, deleting = m[1], m[2] != ""
	} else {
		return state.Invalid()
	}
	bucket := collection(doc, extra)
	if bucket == nil {
		return state.Corrupt()
	}
	raw := entryBody(body, kind == "sms" && extra == "")
	if raw == nil || !deleting && (len(raw) == 0 || extra != "" && !validSide(raw)) {
		return state.Invalid()
	}
	var nested obj
	if kind == "contact" && state.Map(raw["content"]) != nil {
		nested = state.Object(raw["content"])
		if nested == nil {
			return state.Invalid()
		}
	}
	id := ""
	if pathID != "" {
		decoded, e := url.PathUnescape(pathID)
		id = state.ID(decoded)
		if e != nil || id == "" {
			return state.Invalid()
		}
	}
	supplied := nested["id"]
	if supplied == nil {
		supplied = raw["id"]
	}
	if supplied != nil && supplied != "" {
		s := state.ID(supplied)
		if s == "" || id != "" && id != s {
			return state.Invalid()
		}
		id = s
	}
	entries := state.Map(bucket["entries"])
	prev := state.Map(entries[id])
	if state.Has(entries, id) && (prev == nil || state.Text(prev["id"]) != id || !validRev(prev["tag"], bucket)) {
		return state.Corrupt()
	}
	edit := pathID != "" || kind == "sms" && id != "" && state.Int(state.First(nested["tag"], raw["tag"], body["tag"])) > 0
	if edit && prev == nil {
		r := fail(404, "not found")
		r.Body["ckey"] = ckey
		return r
	}
	typeChanged := kind == "contact" && raw["type"] != nil && state.Text(raw["type"]) != state.Text(prev["type"])
	if prev != nil && (!edit || state.Stale(prev, "tag", body, raw, nested) || typeChanged || prev["deleted"] == true && !deleting) {
		r := fail(409, "conflict")
		r.Body["ckey"], r.Body["conflictEntry"], r.Body["data"] = ckey, prev, obj{"ckey": ckey, "conflictEntry": prev}
		return r
	}
	if id == "" {
		n := state.Int(bucket["idCounter"])
		for {
			if n >= state.MaxSafe {
				return state.Corrupt()
			}
			n++
			id = state.Text(n)
			if !state.Has(entries, id) {
				break
			}
		}
		bucket["idCounter"] = n
	}
	counter := state.Int(bucket["tagCounter"]) + 1
	if counter > state.MaxSafe {
		return state.Corrupt()
	}
	bucket["tagCounter"] = counter
	tag := state.Text(counter)
	now := time.Now().UnixMilli()
	var rec obj
	if deleting {
		rec = state.Merge(prev, obj{"deleted": true, "status": "deleted", "tag": tag, "modifyDate": now})
	} else {
		created := prev["createDate"]
		if created == nil {
			created = state.Int(state.First(raw["createDate"], now))
		}
		status := state.First(raw["status"], prev["status"], "normal")
		if extra != "" {
			status = "normal"
		}
		rec = state.Merge(prev, raw, obj{"id": id, "tag": tag, "type": state.First(raw["type"], prev["type"], extra, kind), "status": status, "createDate": created, "modifyDate": now})
	}
	if content := state.Map(rec["content"]); kind == "contact" && content != nil {
		rec["content"] = state.Merge(content, obj{"id": id, "tag": tag, "status": rec["status"]})
	}
	entries[id] = rec
	return outcome(rec, ckey, omitEntry(deleting, extra != "", batch, kind, body))
}

func validRev(v any, bucket obj) bool {
	n, ok := state.Number(v)
	return ok && n >= 1 && n == float64(int64(n)) && int64(n) <= state.Int(bucket["tagCounter"])
}

func omitEntry(deleting, side, batch bool, kind string, body obj) bool {
	return deleting && (side || batch && (kind == "calllog" && state.Has(body, "entry") || kind == "sms" && !state.Has(body, "tag") && !state.Has(body, "entry")))
}
