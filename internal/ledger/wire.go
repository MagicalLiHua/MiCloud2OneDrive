// Package ledger implements the shared on-disk and cloud storage formats.
package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strconv"
	"unicode/utf8"

	"github.com/huali/m2od/internal/provider"
)

// JSONStore is the subset shared by every StorageProvider.
type JSONStore interface {
	GetJSON(context.Context, string, any) (bool, *provider.Error)
	PutJSONAtomic(context.Context, string, any) *provider.Error
}

const MaxSafeInteger = 1<<53 - 1

var errJSON = errors.New("invalid wire JSON")

// WireJSON produces compact JSON.stringify-compatible JSON. Struct fields
// retain declaration order; integer property names precede ordinary keys.
func WireJSON(v any) ([]byte, error) {
	b, e := json.Marshal(v)
	if e != nil {
		return nil, e
	}
	return CompactJS(b)
}

// CompactJS keeps the source order of ordinary keys, including those in
// manifests produced by JS. Re-marshalling through map would lose that order.
func CompactJS(raw []byte) ([]byte, error) {
	if !utf8.Valid(raw) {
		return nil, errJSON
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	b, e := emit(nil, d, 0)
	if e != nil {
		return nil, e
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, errJSON
	}
	return b, nil
}

func quote(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\r':
			dst = append(dst, '\\', 'r')
		default:
			if c < 32 {
				dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
			} else {
				dst = append(dst, c)
			}
		}
	}
	return append(dst, '"')
}

func emit(dst []byte, d *json.Decoder, depth int) ([]byte, error) {
	if depth > 512 {
		return nil, errJSON
	}
	t, e := d.Token()
	if e != nil {
		return nil, e
	}
	switch v := t.(type) {
	case string:
		return quote(dst, v), nil
	case json.Delim:
		switch v {
		case '[':
			dst = append(dst, '[')
			for i := 0; d.More(); i++ {
				if i > 0 {
					dst = append(dst, ',')
				}
				dst, e = emit(dst, d, depth+1)
				if e != nil {
					return nil, e
				}
			}
			_, e = d.Token()
			return append(dst, ']'), e
		case '{':
			type field struct {
				index      uint64
				start, end int
			}
			var fields []field
			seen := map[string]bool{}
			dst = append(dst, '{')
			base := len(dst)
			ordered := true
			for d.More() {
				key, err := d.Token()
				s, ok := key.(string)
				if err != nil || !ok || seen[s] {
					return nil, errJSON
				}
				seen[s] = true
				idx, err := strconv.ParseUint(s, 10, 32)
				if err != nil || strconv.FormatUint(idx, 10) != s {
					idx = 1<<32 - 1
				}
				if len(fields) > 0 {
					if fields[len(fields)-1].index > idx {
						ordered = false
					}
					dst = append(dst, ',')
				}
				start := len(dst)
				dst = append(quote(dst, s), ':')
				dst, e = emit(dst, d, depth+1)
				if e != nil {
					return nil, e
				}
				fields = append(fields, field{idx, start, len(dst)})
			}
			if !ordered {
				sort.SliceStable(fields, func(i, j int) bool { return fields[i].index < fields[j].index })
				buf := make([]byte, 0, len(dst)-base)
				for i, f := range fields {
					if i != 0 {
						buf = append(buf, ',')
					}
					buf = append(buf, dst[f.start:f.end]...)
				}
				copy(dst[base:], buf)
			}
			_, e = d.Token()
			return append(dst, '}'), e
		}
	case float64:
		if v == 0 {
			return append(dst, '0'), nil
		}
	}
	b, e := json.Marshal(t)
	return append(dst, b...), e
}
