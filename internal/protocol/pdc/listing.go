package pdc

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

var decimal = regexp.MustCompile(`^[1-9][0-9]*$`)
var tokenRE = regexp.MustCompile(`^([0-9]+)(?::[0-9]+)?$`)
var cursorRE = regexp.MustCompile(`^([\w-]{1,128})\.([\w-]{43})$`)
var b64 = base64.RawURLEncoding

func idHash(r obj) string {
	b, _ := ledger.WireJSON(r["id"])
	s := sha256.Sum256(b)
	return b64.EncodeToString(s[:])
}

func ordered(doc obj, filter func(obj) bool) []obj {
	rows := []obj{}
	for _, v := range state.Map(doc["records"]) {
		r := format(state.Map(v))
		if filter(r) {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a["watermark"] == b["watermark"] {
			return text(a["id"]) < text(b["id"])
		}
		return state.Int(a["watermark"]) < state.Int(b["watermark"])
	})
	return rows
}

func (h *Handler) list(doc obj, rel string, q url.Values, id string, children bool) Response {
	for _, k := range []string{"limit", "type", "parentId", "beginKey", "cursor", "nextCursor", "syncToken"} {
		if len(q[k]) > 1 {
			return state.Invalid()
		}
	}
	limit := 100
	if q.Has("offset") {
		return state.Invalid()
	}
	if q.Has("limit") {
		v := q.Get("limit")
		n, e := strconv.ParseInt(v, 10, 64)
		if e != nil || !decimal.MatchString(v) || n > ledger.MaxSafeInteger {
			return state.Invalid()
		}
		limit = int(min(n, 200))
	}
	var parent, typ any
	if q.Has("type") {
		typ = q.Get("type")
	}
	if q.Has("parentId") {
		parent = q.Get("parentId")
	}
	kind := "index"
	if children {
		s, e := url.PathUnescape(id)
		if e != nil || !utf8.ValidString(s) || state.ID(s) == "" || parent != nil && parent != s {
			return state.Invalid()
		}
		parent = s
		kind = "children"
	}
	var token string
	set := false
	for _, k := range []string{"beginKey", "cursor", "nextCursor", "syncToken"} {
		if q.Has(k) {
			v := q.Get(k)
			if set && token != v {
				return state.Invalid()
			}
			token = v
			set = true
		}
	}
	h.once.Do(func() { rand.Read(h.key[:]) })
	scope, _ := ledger.WireJSON([]any{rel, kind, parent, typ})
	sign := func(v string) string {
		mac := hmac.New(sha256.New, h.key[:])
		mac.Write(scope)
		mac.Write([]byte(v))
		return b64.EncodeToString(mac.Sum(nil))
	}
	rows := ordered(doc, func(r obj) bool {
		return (parent == nil || text(r["parentId"]) == parent) && (typ == nil || r["type"] == typ)
	})
	revision := state.Int(doc["watermark"])
	if token != "" && !(token == "0" && q.Has("syncToken")) {
		m := cursorRE.FindStringSubmatch(token)
		if m == nil || !hmac.Equal([]byte(sign(m[1])), []byte(m[2])) {
			return state.Invalid()
		}
		raw, e := b64.DecodeString(m[1])
		var a []any
		if e != nil || json.Unmarshal(raw, &a) != nil || len(a) != 3 {
			return state.Invalid()
		}
		if state.Int(a[0]) != revision {
			r := fail(409, "stale cursor; restart listing")
			r.Body["result"] = "conflict"
			return r
		}
		// Seek to the watermark; only ties need the cursor's exact ID check.
		wm := state.Int(a[1])
		i := sort.Search(len(rows), func(i int) bool { return state.Int(rows[i]["watermark"]) >= wm })
		for i < len(rows) && state.Int(rows[i]["watermark"]) == wm && a[2] != idHash(rows[i]) {
			i++
		}
		if i == len(rows) || state.Int(rows[i]["watermark"]) != wm {
			return state.Invalid()
		}
		rows = rows[i+1:]
	}
	more := len(rows) > limit
	cursor := ""
	if more {
		rows = rows[:limit]
		last := rows[limit-1]
		b, _ := json.Marshal([]any{revision, last["watermark"], idHash(last)})
		v := b64.EncodeToString(b)
		cursor = v + "." + sign(v)
	}
	return state.OK(obj{
		"records":    rows,
		"hasMore":    more,
		"lastPage":   !more,
		"beginKey":   cursor,
		"cursor":     cursor,
		"nextCursor": cursor,
		"syncToken":  cursor,
	})
}

func feed(doc obj, q url.Values) Response {
	raw := q.Get("syncToken")
	wm := q.Get("watermark")
	if wm == "" {
		wm = "0"
		if m := tokenRE.FindStringSubmatch(raw); m != nil {
			wm = m[1]
		}
	}
	n, e := strconv.ParseInt(wm, 10, 64)
	limit, err := strconv.ParseInt(text(q.Get("limit"), "100"), 10, 64)
	if e != nil || err != nil || n < 0 || n > ledger.MaxSafeInteger || limit < 1 || limit > ledger.MaxSafeInteger {
		return state.Invalid()
	}
	rows := ordered(doc, func(r obj) bool { return state.Int(r["watermark"]) > n })
	page := rows[:min(int64(len(rows)), limit, 200)]
	next := state.Int(doc["watermark"])
	var token string
	if len(page) > 0 {
		next = state.Int(page[len(page)-1]["watermark"])
		token = text(next)
	} else {
		var prev int64
		prefix := text(next) + ":"
		if strings.HasPrefix(raw, prefix) {
			prev = state.Int(strings.TrimPrefix(raw, prefix))
		}
		token = prefix + text(max(time.Now().UnixMilli(), prev+1))
	}
	return state.OK(obj{"records": page, "watermark": next, "syncToken": token, "hasMore": len(rows) > len(page)})
}
