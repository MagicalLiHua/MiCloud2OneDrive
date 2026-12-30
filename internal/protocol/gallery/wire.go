package gallery

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	syncstate "github.com/huali/m2od/internal/protocol/micloudsync/state"
)

type Row = map[string]any
type Response = syncstate.Response

var errJSON = errors.New("invalid or ambiguous gallery JSON")

// ParseUniqueJSON preserves number tokens and checks decoded object keys at
// every level (so "id" and "\u0069d" conflict). It accepts exactly one value.
func ParseUniqueJSON(raw []byte) (any, error) {
	if !utf8.Valid(raw) {
		return nil, errJSON
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, err := readValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, errJSON
	}
	return v, nil
}

func readValue(d *json.Decoder, depth int) (any, error) {
	if depth > 128 {
		return nil, errJSON
	}
	t, e := d.Token()
	if e != nil {
		return nil, errJSON
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	var out any
	switch delim {
	case '{':
		m := Row{}
		for d.More() {
			k, e := d.Token()
			name, ok := k.(string)
			if e != nil || !ok || has(m, name) {
				return nil, errJSON
			}
			m[name], e = readValue(d, depth+1)
			if e != nil {
				return nil, e
			}
		}
		out = m
	case '[':
		a := []any{}
		for d.More() {
			v, e := readValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		out = a
	default:
		return nil, errJSON
	}
	if _, err := d.Token(); err != nil {
		return nil, errJSON
	}
	return out, nil
}

// UniqueParams merges query and form values before flattening. Handlers must
// not use Values.Get or decode raw JSON into a map before duplicate checks.
func UniqueParams(values ...url.Values) (Row, error) {
	out := Row{}
	for _, vs := range values {
		for k, v := range vs {
			if k == "" || has(out, k) || len(v) != 1 || !utf8.ValidString(k) || !utf8.ValidString(v[0]) {
				return nil, errJSON
			}
			out[k] = v[0]
		}
	}
	return out, nil
}

func has(r Row, k string) bool { _, ok := r[k]; return ok }
func text(v any) string        { return syncstate.Text(v) }
func number(v any) int64 {
	s := text(v)
	n, e := strconv.ParseInt(s, 10, 64)
	if e != nil || n < 0 || strconv.FormatInt(n, 10) != s {
		return -1
	}
	return n
}
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number, int, int64, float64:
		return text(x) != "0"
	}
	return true
}

var stockID = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)
var sha1Pattern = regexp.MustCompile(`^[A-Fa-f0-9]{40}$`)

func validID(s string) bool   { return stockID.MatchString(s) }
func validSHA1(s string) bool { return sha1Pattern.MatchString(s) }

func digestTuple(values ...any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(values) != nil {
		return ""
	}
	b := jsSeparators(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func jsSeparators(b []byte) []byte {
	// JSON.stringify does not escape JS line/paragraph separators. Preserve
	// literal backslashes, e.g. a file name containing the text "\u2028".
	if bytes.Contains(b, []byte(`\u202`)) {
		out := make([]byte, 0, len(b))
		for i := 0; i < len(b); i++ {
			if b[i] == '\\' && i+1 < len(b) {
				if i+6 <= len(b) && (string(b[i:i+6]) == `\u2028` || string(b[i:i+6]) == `\u2029`) {
					out = append(out, 0xe2, 0x80, 0xa8+b[i+5]-'8')
					i += 5
					continue
				}
				out = append(out, b[i])
				i++
			}
			out = append(out, b[i])
		}
		b = out
	}
	return b
}

func receiptKey(q Query) string { return digestTuple(q.AlbumID, q.FileName, q.SHA1, q.Size) }

func decode(v any) any {
	if s, ok := v.(string); ok {
		u, _ := ParseUniqueJSON([]byte(s))
		return u
	}
	return v
}
func object(v any) Row  { m, _ := decode(v).(Row); return m }
func array(v any) []any { return syncstate.Array(decode(v)) }
func first(r Row, keys ...string) string {
	for _, k := range keys {
		if has(r, k) {
			return text(r[k])
		}
	}
	return ""
}

func wireValue(v any) any {
	switch x := v.(type) {
	case Row:
		out := make(Row, len(x))
		for k, v := range x {
			if !strings.HasPrefix(k, "_") {
				// Gallery stores description as either an object or JSON in a
				// string. Preserve the representation, not private nested keys.
				if str, yes := v.(string); yes && k == "description" && strings.HasPrefix(strings.TrimSpace(str), "{") &&
					(strings.Contains(str, `"_`) || strings.Contains(str, `"\u005f`) || strings.Contains(str, `"\u005F`)) {
					if doc := object(str); doc != nil {
						if clean, err := json.Marshal(wireValue(doc)); err == nil {
							out[k] = string(clean)
							continue
						}
					}
				}
				out[k] = wireValue(v)
			}
		}
		return out
	case []Row:
		out := make([]Row, len(x))
		for i, r := range x {
			out[i] = wireValue(r).(Row)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = wireValue(v)
		}
		return out
	case map[string]Row:
		out := Row{}
		for k, v := range x {
			if !strings.HasPrefix(k, "_") {
				out[k] = wireValue(v)
			}
		}
		return out
	}
	return v
}

func ok(data Row) Response {
	return Response{StatusCode: 200, Body: Row{"result": "ok", "code": 0, "description": "成功", "data": wireValue(data)}}
}
func failure(code int, why string) Response { return syncstate.Error(code, why) }
func invalid() Response                     { return failure(400, "invalid gallery parameters") }
func paused() Response                      { return failure(503, "GALLERY_MEDIA_PAUSED") }
func unsupported() Response                 { return failure(501, "unsupported gallery operation") }
func tooLarge() Response                    { return failure(413, "GALLERY_STREAMING_REQUIRED") }
func conflict() Response                    { return failure(409, "media revision conflict") }
func missing() Response                     { return failure(404, "media not found") }

// Normalize application-supplied Go values (including []Row) to ordinary
// JSON, detaching request ownership before a draft can outlive the request.
func ownParams(p Row) (Row, error) {
	if p == nil {
		return Row{}, nil
	}
	b, e := json.Marshal(p)
	if e != nil || len(b) > 2<<20 {
		return nil, errJSON
	}
	v, e := ParseUniqueJSON(b)
	if e != nil {
		return nil, e
	}
	return v.(Row), nil
}

// Inspect wrappers before flattening them. Multiple textual forms of a
// selector, even across separate data and content maps, must not shadow.
type envelope struct {
	parts   []Row
	content Row
}

func canonicalKey(k string) string {
	switch k {
	case "albumId":
		return "groupId"
	case "galleryItemId", "itemId":
		return "id"
	case "file_name":
		return "fileName"
	case "upload_id", "file_meta":
		return "uploadId"
	}
	return k
}

func sameCanonicalValue(canon string, a, b any) bool {
	switch canon {
	case "sha1":
		sa, okA := a.(string)
		sb, okB := b.(string)
		return okA && okB && validSHA1(sa) && validSHA1(sb) && strings.EqualFold(sa, sb)
	case "md5":
		sa, okA := a.(string)
		sb, okB := b.(string)
		return okA && okB && steadyMD5.MatchString(sa) && steadyMD5.MatchString(sb) && strings.EqualFold(sa, sb)
	case "groupId", "id", "tag", "size":
		return aliasScalar(a) && aliasScalar(b) && text(a) == text(b)
	case "fileName", "uploadId":
		sa, okA := a.(string)
		sb, okB := b.(string)
		return okA && okB && sa != "" && sa == sb
	case "resolution":
		return steadyResolution.MatchString(text(a)) && steadyResolution.MatchString(text(b)) && text(a) == text(b)
	default:
		return reflect.DeepEqual(a, b)
	}
}

func unpack(p Row, trash bool) (envelope, bool) {
	parts := []Row{p}
	outer := p
	if has(p, "data") {
		if has(p, "content") || has(p, "ids") {
			return envelope{}, false
		}
		outer = object(p["data"])
		if outer == nil || has(outer, "data") {
			return envelope{}, false
		}
		parts = append(parts, outer)
	}
	c := outer
	if has(outer, "content") && !trash {
		c = object(outer["content"])
		if c == nil || has(c, "data") || has(c, "content") {
			return envelope{}, false
		}
		parts = append(parts, c)
	}
	crossValues := map[string]any{}
	for idx, part := range parts {
		layerSeen := map[string]bool{}
		for k, v := range part {
			key := canonicalKey(k)
			if layerSeen[key] {
				return envelope{}, false
			}
			if strings.HasPrefix(k, "_") && !(idx == 0 && (k == "_apkversion" || k == "_backend")) {
				return envelope{}, false
			}
			if prev, exists := crossValues[key]; exists {
				if !sameCanonicalValue(key, prev, v) {
					return envelope{}, false
				}
			} else {
				crossValues[key] = v
			}
			layerSeen[key] = true
		}
	}
	return envelope{parts, c}, true
}

func (e envelope) field(keys ...string) (any, bool) {
	var v any
	found := false
	canon := ""
	for _, p := range e.parts {
		for _, k := range keys {
			if !has(p, k) {
				continue
			}
			c := canonicalKey(k)
			if found {
				if !sameCanonicalValue(canon, v, p[k]) {
					return nil, false
				}
				continue
			}
			v = p[k]
			canon = c
			found = true
		}
	}
	return v, true
}

func checkPayload(v any, depth int) Response {
	if depth > 32 {
		return invalid()
	}
	switch x := v.(type) {
	case Row:
		for k, n := range x {
			switch k {
			case "encryptInfo", "recordKey":
				return failure(422, "UNSUPPORTED_ENCRYPTED_MEDIA")
			case "replaceId", "replaceSha1":
				return failure(501, "media replacement unsupported")
			case "verifyOnly", "claimId", "reuse", "recipe", "remoteItemId", "folderId", "driveId", "allowCreate", "targetPath", "targetParentId", "allowChanges", "dedupOnly", "allowedDigests":
				return invalid()
			case "data", "content", "thumbnailInfos", "requestThumbMeta", "kss", "commitMetas", "kssCommit", "commit_meta", "commit_metas":
				if s, isString := n.(string); isString {
					var err error
					n, err = ParseUniqueJSON([]byte(s))
					if err != nil {
						return invalid()
					}
				}
			}
			if r := checkPayload(n, depth+1); r.StatusCode != 0 {
				return r
			}
		}
	case []any:
		for _, n := range x {
			if r := checkPayload(n, depth+1); r.StatusCode != 0 {
				return r
			}
		}
	}
	return Response{}
}
