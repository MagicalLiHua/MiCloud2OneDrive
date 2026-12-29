package ledger

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"unicode/utf8"
)

const (
	DeltaFormat  = "m2od-gallery-delta-v1"
	LegacyFormat = "m2od-gallery-gz-v1"
	GalleryHead  = "gallery/state.json"
	Slot0        = "gallery/state.json.gz"
	Slot1        = "gallery/state.1.json.gz"
	maxFrame     = 1 << 20
	maxBase      = 128 << 20
)

var (
	ErrDelta     = errors.New("INVALID_GALLERY_DELTA")
	shaPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	quickPattern = regexp.MustCompile(`^[A-Za-z0-9+/]{27}=$`)
	idPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

type GalleryState = map[string]any
type Operation = map[string]any
type Counters struct {
	Tag int64 `json:"tagCounter"`
	ID  int64 `json:"idCounter"`
}

type Base struct {
	Path     string `json:"path"`
	Bytes    int    `json:"bytes"`
	SHA256   string `json:"sha256"`
	QuickXor string `json:"quickXor"`
}

type DeltaPointer struct {
	Format     string   `json:"format"`
	Base       Base     `json:"base"`
	BaseSeq    int64    `json:"baseSeq"`
	Deltas     []int    `json:"deltas"`
	DeltaBytes int      `json:"deltaBytes"`
	HeadSeq    int64    `json:"headSeq"`
	HeadSHA256 string   `json:"headSha256"`
	Counters   Counters `json:"counters"`
	UpdatedAt  int64    `json:"updatedAt"`
}

type LegacyPointer struct {
	Format     string `json:"format"`
	GZPath     string `json:"gzPath"`
	SHA256     string `json:"sha256"`
	RawBytes   int    `json:"rawBytes"`
	GZBytes    int    `json:"gzBytes"`
	ItemCount  int    `json:"itemCount"`
	TagCounter int64  `json:"tagCounter"`
}

type Plan struct {
	Path    string
	Bytes   []byte
	Pointer DeltaPointer
}

type frame struct {
	Seq        int64       `json:"seq"`
	BaseSeq    int64       `json:"baseSeq"`
	PrevSHA256 string      `json:"prevSha256"`
	PrevBytes  int         `json:"prevBytes"`
	Ops        []Operation `json:"ops"`
	CreatedAt  int64       `json:"createdAt"`
}

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func QuickXorHash(b []byte) string {
	var sum [20]byte
	binary.LittleEndian.PutUint64(sum[12:], uint64(len(b)))
	for i, c := range b {
		bit := i * 11 % 160
		sum[bit/8] ^= c << (bit % 8)
		sum[(bit/8+1)%20] ^= c >> (8 - bit%8)
	}
	return base64.StdEncoding.EncodeToString(sum[:])
}

func framePath(h string) string { return "gallery/delta-" + h + ".json.gz" }
func opposite(path string) string {
	if path == Slot0 {
		return Slot1
	}
	return Slot0
}

func slot(path string) bool { return path == Slot0 || path == Slot1 }
func safe(v int64) bool     { return v >= 0 && v <= MaxSafeInteger }
func number(x any) (int64, bool) {
	f, ok := x.(float64)
	return int64(f), ok && f == math.Trunc(f) && f >= 0 && f <= MaxSafeInteger
}

func counters(m GalleryState) (Counters, bool) {
	t, a := number(m["tagCounter"])
	id, b := number(m["idCounter"])
	return Counters{t, id}, a && b
}

func obj(v any) GalleryState { m, _ := v.(map[string]any); return m }
func shape(s GalleryState) bool {
	_, f := s["format"]
	_, g := s["gzPath"]
	_, ok := counters(s)
	return !f && !g && ok && obj(s["items"]) != nil && obj(s["albums"]) != nil && obj(s["thumbnails"]) != nil
}

func (p DeltaPointer) tipBytes() int {
	if len(p.Deltas) == 0 {
		return p.Base.Bytes
	}
	return p.Deltas[len(p.Deltas)-1]
}

func (p DeltaPointer) Validate() error {
	n := p.HeadSeq - p.BaseSeq
	b := p.Base
	if p.Format != DeltaFormat ||
		!safe(p.BaseSeq) ||
		!safe(p.HeadSeq) ||
		!safe(p.UpdatedAt) ||
		!safe(p.Counters.ID) ||
		!safe(p.Counters.Tag) ||
		!slot(b.Path) ||
		b.Bytes <= 0 ||
		b.Bytes > maxBase ||
		!shaPattern.MatchString(b.SHA256) ||
		!quickPattern.MatchString(b.QuickXor) ||
		!shaPattern.MatchString(p.HeadSHA256) ||
		n < 0 ||
		n > 64 ||
		p.Deltas == nil ||
		len(p.Deltas) != min(int(n), 4) ||
		p.DeltaBytes < 0 ||
		p.DeltaBytes > int(n)*maxFrame ||
		(n == 0) != (p.HeadSHA256 == b.SHA256) {
		return ErrDelta
	}
	total := 0
	for _, v := range p.Deltas {
		if v <= 0 || v > maxFrame {
			return ErrDelta
		}
		total += v
	}
	raw, _ := json.Marshal(p)
	if len(raw) >= 512 || n > 4 && total >= p.DeltaBytes || n <= 4 && total != p.DeltaBytes {
		return ErrDelta
	}
	return nil
}

func (p DeltaPointer) CompactionStatus(maxDeltas int, ratio float64) (string, error) {
	if p.Validate() != nil || maxDeltas < 1 || maxDeltas > 64 || ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return "", ErrDelta
	}
	if p.HeadSeq-p.BaseSeq >= int64(maxDeltas) {
		return "maxDeltas", nil
	}
	if float64(p.DeltaBytes)/float64(p.Base.Bytes) >= ratio {
		return "maxDeltaBytesRatio", nil
	}
	return "", nil
}

// Require all fields, exact spelling and no null substitutions for zero values.
func exact(raw []byte, out any) bool {
	var a, b any
	if json.Unmarshal(raw, out) != nil || json.Unmarshal(raw, &a) != nil {
		return false
	}
	r, e := json.Marshal(out)
	return e == nil && json.Unmarshal(r, &b) == nil && reflect.DeepEqual(a, b)
}

func ParseDeltaPointer(raw []byte) (DeltaPointer, error) {
	var p DeltaPointer
	if _, e := CompactJS(raw); e != nil || !exact(raw, &p) || p.Validate() != nil {
		return DeltaPointer{}, ErrDelta
	}
	return p, nil
}

func compress(raw []byte, limit int) ([]byte, error) {
	if len(raw) > limit {
		return nil, ErrDelta
	}
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.OS = 3
	if _, e := w.Write(raw); e != nil {
		return nil, e
	}
	if e := w.Close(); e != nil {
		return nil, e
	}
	if buf.Len() > limit {
		return nil, ErrDelta
	}
	return buf.Bytes(), nil
}

func unpack(b []byte, limit int, canonical bool) ([]byte, error) {
	r := bytes.NewReader(b)
	z, e := gzip.NewReader(r)
	if e != nil {
		return nil, ErrDelta
	}
	defer z.Close()
	z.Multistream(false)
	raw, e := io.ReadAll(io.LimitReader(z, int64(limit)+1))
	if e != nil || r.Len() != 0 || len(raw) > limit || !utf8.Valid(raw) {
		return nil, ErrDelta
	}
	if canonical {
		c, e := CompactJS(raw)
		if e != nil || !bytes.Equal(raw, c) {
			return nil, ErrDelta
		}
	}
	return raw, nil
}

func EncodeBase(state GalleryState, active string, seq, now int64) (Plan, error) {
	raw, e := WireJSON(state)
	var s GalleryState
	if e != nil || active != "" && !slot(active) || json.Unmarshal(raw, &s) != nil || !shape(s) {
		return Plan{}, ErrDelta
	}
	return basePlan(raw, s, active, seq, now)
}

func basePlan(raw []byte, s GalleryState, active string, seq, now int64) (Plan, error) {
	b, e := compress(raw, maxBase)
	if e != nil {
		return Plan{}, e
	}
	base := Base{opposite(active), len(b), digest(b), QuickXorHash(b)}
	c, _ := counters(s)
	p := DeltaPointer{DeltaFormat, base, seq, []int{}, 0, seq, base.SHA256, c, now}
	return Plan{base.Path, b, p}, p.Validate()
}

func apply(ops []Operation, c *Counters, s GalleryState) error {
	if len(ops) == 0 || len(ops) > 4096 {
		return ErrDelta
	}
	for _, op := range ops {
		kind, _ := op["op"].(string)
		if kind == "setCounters" {
			n, ok := counters(op)
			if !ok || len(op) != 3 || n.Tag < c.Tag || n.ID < c.ID {
				return ErrDelta
			}
			*c = n
			if s != nil {
				s["tagCounter"] = float64(n.Tag)
				s["idCounter"] = float64(n.ID)
			}
			continue
		}
		id, _ := op["id"].(string)
		if !idPattern.MatchString(id) || id == "__proto__" || id == "constructor" || id == "prototype" {
			return ErrDelta
		}
		key := "items"
		if kind == "upsertAlbum" || kind == "deleteAlbum" {
			key = "albums"
		}
		switch kind {
		case "deleteAlbum", "deleteItem":
			if len(op) != 2 {
				return ErrDelta
			}
			delete(obj(s[key]), id)
			if key == "items" {
				delete(obj(s["thumbnails"]), id)
			}
		case "upsertAlbum", "upsertItem":
			value := obj(op["value"])
			v, has := value["id"]
			thumb, t := op["thumbnails"]
			if value == nil ||
				has && v != id ||
				!t && len(op) != 3 ||
				t && (len(op) != 4 ||
					key != "items" ||
					thumb != nil && obj(thumb) == nil) {
				return ErrDelta
			}
			if s != nil {
				obj(s[key])[id] = value
				if t {
					if thumb == nil {
						delete(obj(s["thumbnails"]), id)
					} else {
						obj(s["thumbnails"])[id] = thumb
					}
				}
			}
		default:
			return ErrDelta
		}
	}
	return nil
}

func EncodeDelta(p DeltaPointer, ops []Operation, now int64) (Plan, error) {
	if p.Validate() != nil || p.HeadSeq-p.BaseSeq >= 64 || !safe(p.HeadSeq+1) || !safe(now) {
		return Plan{}, ErrDelta
	}
	raw, e := WireJSON(frame{p.HeadSeq + 1, p.BaseSeq, p.HeadSHA256, p.tipBytes(), ops, now})
	var f frame
	if e != nil || len(raw) > maxFrame || json.Unmarshal(raw, &f) != nil || apply(f.Ops, &p.Counters, nil) != nil {
		return Plan{}, ErrDelta
	}
	b, e := compress(raw, maxFrame)
	if e != nil {
		return Plan{}, e
	}
	p.HeadSeq++
	p.HeadSHA256 = digest(b)
	p.UpdatedAt = now
	p.DeltaBytes += len(b)
	p.Deltas = append(append([]int{}, p.Deltas[max(0, len(p.Deltas)-3):]...), len(b))
	return Plan{framePath(p.HeadSHA256), b, p}, p.Validate()
}
