package ledger

import (
	"bytes"
	"context"
	"encoding/json"
)

// The JS journal hashes JSON.stringify(state). A Go map is sufficient for
// API consumers but not for re-encoding a foreign snapshot in insertion order.
// Keep the raw values opaque, including unknown settings and nested objects.
type orderedObject struct {
	keys      []string
	positions map[string]int
	values    map[string]json.RawMessage
}

func parseObject(raw []byte) (*orderedObject, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if v, e := d.Token(); e != nil || v != json.Delim('{') {
		return nil, ErrDelta
	}
	o := &orderedObject{positions: map[string]int{}, values: map[string]json.RawMessage{}}
	for d.More() {
		k, e := d.Token()
		key, ok := k.(string)
		if e != nil || !ok {
			return nil, ErrDelta
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, ErrDelta
		}
		o.set(key, v)
	}
	if _, e := d.Token(); e != nil {
		return nil, ErrDelta
	}
	return o, nil
}

func (o *orderedObject) set(k string, v json.RawMessage) {
	if v == nil {
		delete(o.positions, k)
		delete(o.values, k)
		return
	}
	if _, ok := o.positions[k]; !ok {
		o.positions[k] = len(o.keys)
		o.keys = append(o.keys, k)
	}
	o.values[k] = v
}

func (o *orderedObject) encode() []byte {
	b := []byte{'{'}
	for i, k := range o.keys {
		if pos, ok := o.positions[k]; !ok || pos != i {
			continue
		}
		if len(b) > 1 {
			b = append(b, ',')
		}
		b = append(quote(b, k), ':')
		b = append(b, o.values[k]...)
	}
	return append(b, '}')
}

type rawOp struct {
	Kind    string          `json:"op"`
	ID      string          `json:"id"`
	Value   json.RawMessage `json:"value"`
	Thumb   json.RawMessage `json:"thumbnails"`
	Tag     json.RawMessage `json:"tagCounter"`
	Counter json.RawMessage `json:"idCounter"`
}

type orderedReplay struct {
	base   []byte
	frames []struct {
		Ops []rawOp `json:"ops"`
	}
}

func (o *orderedReplay) push(raw []byte) error {
	var f struct {
		Ops []rawOp `json:"ops"`
	}
	if e := json.Unmarshal(raw, &f); e != nil {
		return e
	}
	o.frames = append(o.frames, f)
	return nil
}

func (o *orderedReplay) encode() ([]byte, error) {
	if len(o.frames) == 0 {
		return CompactJS(o.base)
	}
	root, e := parseObject(o.base)
	if e != nil {
		return nil, e
	}
	items, e := parseObject(root.values["items"])
	if e != nil {
		return nil, e
	}
	albums, e := parseObject(root.values["albums"])
	if e != nil {
		return nil, e
	}
	thumbs, e := parseObject(root.values["thumbnails"])
	if e != nil {
		return nil, e
	}
	for i := len(o.frames) - 1; i >= 0; i-- {
		for _, op := range o.frames[i].Ops {
			switch op.Kind {
			case "setCounters":
				root.set("tagCounter", op.Tag)
				root.set("idCounter", op.Counter)
			case "upsertAlbum", "deleteAlbum":
				albums.set(op.ID, op.Value)
			case "deleteItem":
				items.set(op.ID, nil)
				thumbs.set(op.ID, nil)
			case "upsertItem":
				items.set(op.ID, op.Value)
				if op.Thumb != nil {
					if bytes.Equal(op.Thumb, []byte("null")) {
						op.Thumb = nil
					}
					thumbs.set(op.ID, op.Thumb)
				}
			}
		}
	}
	root.set("items", items.encode())
	root.set("albums", albums.encode())
	root.set("thumbnails", thumbs.encode())
	return CompactJS(root.encode())
}

// ReadJSON returns the verified JS wire order, suitable for journal checksums.
func (l *GalleryDeltaLedger) ReadJSON(ctx context.Context) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ordered orderedReplay
	if _, _, _, e := l.readOrdered(ctx, &ordered); e != nil {
		return nil, e
	}
	return ordered.encode()
}
