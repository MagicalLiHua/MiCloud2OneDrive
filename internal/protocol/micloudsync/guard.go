package micloudsync

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

// Policy is a trusted immutable roster, never populated from request fields.
// Permit can revoke a grant during I/O.
type Policy struct {
	SMS, CallLog bool
	Bindings     map[int]string
	Permit       func(store string) bool
	ExpiresAt    int64
}

func (p *Policy) allowed(ns string) bool {
	return p != nil && (ns == "sms" && p.SMS || ns == "calllog" && p.CallLog) && (p.ExpiresAt == 0 || time.Now().UnixMilli() < p.ExpiresAt) && (p.Permit == nil || p.Permit(ns))
}

var numeric = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
var tables = map[string]string{"sms": "sms", "mms": "sms", "priaddr": "sms", "stickythread": "sms", "calllog": "calllog"}

var guardedRoute = regexp.MustCompile(`^/(full|sms|mms|calllog|priaddr|stickythread)(?:/(\d+)(/delete)?)?$`)
var binding = regexp.MustCompile(`^/bindId/(\d+)(/|$)`)
var wire = strings.Fields("params path ckey bindId simSlot id tag store table packageName op parts syncTag limit status deleted batchContent pilotFlags bindings acknowledgedTag baseTag partition recordKey")

func clean(m obj) obj {
	out := obj{}
	for k, v := range m {
		if !slices.Contains(wire, k) {
			out[k] = v
		}
	}
	return out
}

func refused(code int) Response {
	switch code {
	case 501:
		return fail(code, "unsupported sync operation")
	case 400:
		return fail(400, "invalid request")
	}
	return fail(code, "sync refused")
}

type packet struct {
	path, body, raw         obj
	sources                 []obj
	batch, deleting, record bool
}

func parsePacket(sub, ns, method string, input obj, item bool) (packet, int) {
	x := packet{path: obj{}}
	if m := binding.FindStringSubmatch(sub); m != nil {
		x.path["bindId"] = m[1]
		sub = strings.TrimPrefix(sub, "/bindId/"+m[1])
		if sub == "" {
			sub = "/"
		}
	}
	if method == "GET" && sub == "/" {
		sub = "/full"
	}
	if method == "POST" && (sub == "/batch" || sub == "/full/batch") {
		if item {
			return x, 501
		}
		x.batch = true
	} else {
		m := guardedRoute.FindStringSubmatch(sub)
		if m == nil || method != "POST" && method != "GET" || method == "GET" && m[3] != "" || m[1] != "full" && tables[m[1]] != ns {
			return x, 501
		}
		if m[1] != "full" {
			x.path["table"] = m[1]
		}
		if m[2] != "" {
			x.path["id"] = m[2]
		}
		x.deleting = m[3] != ""
	}
	x.body = state.Unpack(input)
	if x.body == nil {
		return x, 400
	}
	inner := state.Object(input["params"])
	if state.Has(inner, "path") || !item && state.Has(input, "path") {
		return x, 501
	}
	if state.Has(inner, "params") || state.Has(inner, "batchContent") && state.Has(input, "batchContent") {
		return x, 400
	}
	x.sources = []obj{x.path, input, inner}
	for _, s := range x.sources[1:] {
		for _, k := range []string{"entry", "entity", "data", "content"} {
			if !state.Has(s, k) || k == "content" && state.Map(s[k]) == nil {
				continue
			}
			if x.record {
				return x, 400
			}
			x.raw = state.Object(s[k])
			if x.raw == nil {
				return x, 400
			}
			x.record = true
		}
	}
	if x.record {
		x.sources = append(x.sources, x.raw)
		if state.Map(x.raw["content"]) != nil {
			nested := state.Object(x.raw["content"])
			if nested == nil {
				return x, 400
			}
			x.sources = append(x.sources, nested)
		}
	} else {
		x.raw = x.body
	}
	for _, s := range x.sources {
		if state.Has(s, "bytes") {
			return x, 400
		}
		if state.Has(s, "op") && s["op"] != "create" && s["op"] != "update" && s["op"] != "delete" {
			return x, 501
		}
	}
	return x, 0
}

func legacyPacket(x packet) bool {
	id, version := false, false
	for _, s := range x.sources {
		for _, k := range []string{"bindId", "simSlot", "op", "parts", "packageName", "store", "pilotFlags", "bindings"} {
			if state.Has(s, k) {
				return false
			}
		}
		if s["type"] == "mms" || s["table"] == "mms" {
			return false
		}
		id = id || state.Has(s, "id")
		version = version || state.Int(s["tag"]) > 0
	}
	return x.batch || state.Has(x.path, "id") || !id || version
}

func (h *Handler) guarded(ctx context.Context, method, sub string, p obj, ns string, prefix *regexp.Regexp) (Response, bool) {
	outer, code := parsePacket(sub, ns, method, p, false)
	if code != 0 {
		return refused(code), false
	}
	items := []packet{outer}
	var parent []obj
	legacy := h.Legacy && h.Policy == nil && h.Parts == nil && legacyPacket(outer)
	if outer.batch {
		parent = outer.sources
		batch := state.Batch(outer.body["batchContent"])
		if batch == nil {
			return refused(400), false
		}
		items = nil
		for _, v := range batch {
			path := "/full"
			if state.Has(v, "path") {
				var ok bool
				path, ok = v["path"].(string)
				if !ok {
					return refused(400), false
				}
			}
			x, code := parsePacket(prefix.ReplaceAllString(path, ""), ns, method, v, true)
			if code != 0 {
				return refused(code), false
			}
			items = append(items, x)
			legacy = legacy && legacyPacket(x)
		}
	}
	if legacy {
		return Response{}, true
	}
	if !h.Policy.allowed(ns) {
		return refused(503), false
	}
	if outer.batch && (outer.record || state.Has(outer.body, "parts") || len(items) == 0) {
		return refused(400), false
	}
	requests := make([]request, len(items))
	for i, x := range items {
		req, code := h.Policy.normalize(ns, x, parent, method == "POST")
		if code != 0 {
			return refused(code), false
		}
		if i > 0 && req.partition != requests[0].partition {
			return refused(409), false
		}
		requests[i] = req
	}
	return h.withPartitions(ctx, ns, func(doc obj) (Response, bool) {
		if method == "GET" {
			return h.read(ctx, doc, requests[0], outer.body), false
		}
		return h.write(ctx, doc, requests, outer.batch)
	}), false
}

func (p *Policy) partition(ns, table, bind, slot string) (string, int) {
	if tables[table] != ns {
		return "", 400
	}
	known := map[string]bool{}
	for s, v := range p.Bindings {
		if s < 0 || s > 1 || !numeric.MatchString(v) || known[v] {
			return "", 400
		}
		known[v] = true
	}
	if bind != "" && (!numeric.MatchString(bind) || len(known) > 0 && !known[bind]) {
		return "", 400
	}
	if slot != "" {
		if slot != "0" && slot != "1" {
			return "", 400
		}
		v := p.Bindings[int(state.Int(slot))]
		if v == "" {
			return "", 400
		}
		if bind != "" && bind != v {
			return "", 409
		}
		bind = v
	}
	if bind == "" {
		return "", 400
	}
	return fmt.Sprintf("%s:%s:%x", ns, table, sha256.Sum256([]byte("binding:"+bind))), 0
}

type request struct {
	partition, table, id, tag      string
	data                           obj
	ckey, parts                    any
	deleting, omit, edit, hasParts bool
}

func (p *Policy) normalize(ns string, x packet, parent []obj, writing bool) (request, int) {
	req := request{deleting: x.deleting, ckey: x.body["ckey"]}
	if req.ckey == nil {
		req.ckey = ""
	}
	fields := map[string]string{}
	for _, s := range slices.Concat(parent, x.sources) {
		if state.Has(s, "packageName") && s["packageName"] != "com.miui.micloudsync" {
			return req, 403
		}
		for _, k := range []string{"store", "table", "type", "bindId", "simSlot", "id", "tag", "op"} {
			v, has := s[k]
			if !has {
				continue
			}
			key := k
			if k == "type" {
				if tables[state.Text(v)] == "" {
					continue
				}
				key = "table"
			}
			_, str := v.(string)
			if str && k == "simSlot" || !str && !state.Count(v) || state.Text(v) == "" {
				return req, 400
			}
			if prev, exists := fields[key]; exists && prev != state.Text(v) {
				return req, 409
			}
			fields[key] = state.Text(v)
		}
	}
	if fields["store"] != "" && fields["store"] != ns {
		return req, 409
	}
	req.id, req.tag, req.table = fields["id"], fields["tag"], fields["table"]
	if req.table == "" {
		req.table = ns
	}
	partition, code := p.partition(ns, req.table, fields["bindId"], fields["simSlot"])
	if code != 0 {
		return req, code
	}
	req.partition = partition
	if state.Has(x.body, "batchContent") {
		return req, 501
	}
	if !writing {
		if fields["op"] != "" || x.record {
			return req, 501
		}
		if req.id != "" && !numeric.MatchString(req.id) {
			return req, 400
		}
		return req, 0
	}
	req.edit = state.Has(x.path, "id") || state.Int(req.tag) > 0
	op := "create"
	if req.deleting {
		op = "delete"
	} else if req.edit {
		op = "update"
	}
	if fields["op"] != "" && fields["op"] != op {
		return req, 409
	}
	for _, s := range x.sources {
		if state.Has(s, "parts") {
			if req.hasParts {
				return req, 400
			}
			req.hasParts = true
			req.parts = s["parts"]
		}
	}
	side := req.table == "priaddr" || req.table == "stickythread"
	if !req.deleting {
		if side && !validSide(x.raw) {
			return req, 400
		}
		req.data = clean(x.raw)
		if len(req.data) == 0 && !req.hasParts {
			return req, 400
		}
		if c := state.Map(req.data["content"]); c != nil {
			req.data["content"] = clean(c)
		}
	}
	req.omit = omitEntry(req.deleting, side, len(parent) > 0, ns, x.body)
	return req, 0
}
