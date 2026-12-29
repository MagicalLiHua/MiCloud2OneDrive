package gallery

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

const MaxReuseBytes = config.DefaultMaxFile

var (
	errReuse    = errors.New("UNVERIFIED_GALLERY_REUSE")
	errReusePin = errors.New("REUSE_PIN_REJECTED")
)

func reuseSHA(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

const (
	reuseLittle  = 0x49492a00
	reuseBig     = 0x4d4d002a
	reuseMaxBody = 65535 - 12
)

type reusePart struct {
	lo, hi, end int // TIFF body and end of the complete JPEG, before trailing bytes
}

// Locate exactly one pre-scan APP1 Exif block. Walk every entropy scan to a
// real EOI, respecting stuffed bytes, restart markers and progressive scans.
// Never decode pixels, synthesize missing JPEG markers or discard a trailer.
func reuseParts(b []byte) (reusePart, bool) {
	var part reusePart
	if len(b) < 16 || len(b) > MaxReuseBytes || binary.BigEndian.Uint16(b) != 0xffd8 {
		return part, false
	}
	frame, scan := false, false
	for pos := 2; pos < len(b); {
		if b[pos] != 0xff {
			return part, false
		}
		for pos < len(b) && b[pos] == 0xff {
			pos++
		}
		if pos == len(b) {
			return part, false
		}
		m := b[pos]
		pos++
		if m == 0xd9 {
			part.end = pos
			return part, scan && frame && part.lo >= 16 && part.lo < part.hi
		}
		if m == 0xd8 || m < 0xc0 || m >= 0xd0 && m <= 0xd7 || pos+2 > len(b) {
			return part, false
		}
		n := int(binary.BigEndian.Uint16(b[pos:]))
		if n < 2 || pos+n > len(b) {
			return part, false
		}
		switch m {
		case 0xc0, 0xc1, 0xc2:
			if frame || n < 11 {
				return part, false
			}
			frame = true
		case 0xe1:
			if !scan && n >= 16 && string(b[pos+2:pos+8]) == "Exif\x00\x00" {
				switch binary.BigEndian.Uint32(b[pos+8:]) {
				case reuseLittle, reuseBig:
					if part.lo != 0 {
						return part, false
					}
					part.lo, part.hi = pos+12, pos+n
				}
			}
		case 0xda:
			if !frame || n < 8 {
				return part, false
			}
			scan = true
		}
		pos += n
		if m != 0xda {
			continue
		}
		for {
			next := bytes.IndexByte(b[pos:], 0xff)
			if next < 0 {
				return part, false
			}
			pos += next
			k := pos + 1
			for k < len(b) && b[k] == 0xff {
				k++
			}
			if k == len(b) {
				return part, false
			}
			if b[k] != 0 && (b[k] < 0xd0 || b[k] > 0xd7) {
				break
			}
			pos = k + 1
		}
	}
	return part, false
}

// The only permitted length shift is an exact suffix duplication left behind
// by an in-place metadata rewrite. Neither pixels nor embedded thumbnails may
// change, even if an operator supplies a recipe and both matching hashes.
func reuseProof(a, b []byte) (reusePart, reusePart, error) {
	x, okX := reuseParts(a)
	y, okY := reuseParts(b)
	delta := x.hi - y.hi
	if len(a) != len(b) || !okX || !okY || x.lo != y.lo || delta < -4096 || delta > 4096 ||
		x.end-y.end != delta || !bytes.Equal(a[:x.lo-12], b[:y.lo-12]) ||
		!bytes.Equal(a[x.lo-10:x.lo-4], b[y.lo-10:y.lo-4]) {
		return x, y, errReuse
	}
	short, long, sc, lc := b, a, y, x
	if delta < 0 {
		short, long, sc, lc, delta = a, b, x, y, -delta
	}
	end := len(short) - delta
	if !bytes.Equal(short[sc.hi:end], long[lc.hi:]) || !bytes.Equal(short[end:], long[end:]) {
		return x, y, errReuse
	}
	u, v := a[x.lo:x.hi], b[y.lo:y.hi]
	thumbnail := []byte{0xff, 0xd8, 0xff}
	i, j := bytes.Index(u, thumbnail), bytes.Index(v, thumbnail)
	if (i >= 0 || j >= 0) && (i < 0 || j < 0 || !bytes.Equal(u[i:], v[j:])) {
		return x, y, errReuse
	}
	return x, y, nil
}

// BuildRecipe is an offline, operator-only builder. Instructions are either
// single TIFF bytes or [offset,length] copies from the remote TIFF body.
func BuildRecipe(local, remote []byte) (Row, error) {
	x, y, err := reuseProof(local, remote)
	if err != nil {
		return nil, err
	}
	a, b := local[x.lo:x.hi], remote[y.lo:y.hi]
	ops := []any{}
	literals := 0
	for i := 0; i < len(a); {
		if len(ops) >= 768 {
			return nil, errReuse
		}
		j := -1
		if i+6 <= len(a) {
			j = bytes.Index(b, a[i:i+6])
		}
		if j < 0 {
			literals++
			if literals > 512 {
				return nil, errReuse
			}
			ops = append(ops, int(a[i]))
			i++
			continue
		}
		n := 6
		for i+n < len(a) && j+n < len(b) && a[i+n] == b[j+n] {
			n++
		}
		ops = append(ops, []any{j, n})
		i += n
	}
	recipe := Row{"v": 1, "remoteSha1": reuseSHA(remote), "ops": ops}
	if !bytes.Equal(local[x.lo-4:x.lo], remote[y.lo-4:y.lo]) {
		recipe["flip"] = true
	}
	rebuilt, err := RestoreJPEG(remote, recipe, reuseSHA(local))
	if err != nil || !bytes.Equal(local, rebuilt) {
		return nil, errReuse
	}
	return recipe, nil
}

// Recipe numeric fields must be JSON numbers, never coerced HTTP strings.
func reuseNumber(v any) int64 {
	switch v.(type) {
	case int, int32, int64, uint, uint64, float64, json.Number:
		return number(v)
	}
	return -1
}

type reuseOp struct{ at, n int } // n==0 denotes a literal
type reuseProgram struct {
	local, remote string
	flip          bool
	ops           []reuseOp
}

func reuseCompile(recipe Row, local string) (reuseProgram, error) {
	remote, _ := recipe["remoteSha1"].(string)
	ops, _ := recipe["ops"].([]any)
	flip := has(recipe, "flip")
	var p reuseProgram
	if !validSHA1(local) || strings.ToLower(local) != local || remote == local ||
		!validSHA1(remote) || strings.ToLower(remote) != remote || reuseNumber(recipe["v"]) != 1 ||
		len(ops) == 0 || len(ops) > 768 || flip && (recipe["flip"] != true || len(recipe) != 4) ||
		!flip && len(recipe) != 3 {
		return p, errReuse
	}
	p.local, p.remote, p.flip = local, remote, flip
	literals, size := 0, 0
	for _, raw := range ops {
		if pair, ok := raw.([]any); ok {
			if len(pair) != 2 {
				return p, errReuse
			}
			at, n := reuseNumber(pair[0]), reuseNumber(pair[1])
			if at < 0 || n < 6 || n > reuseMaxBody || at > reuseMaxBody-n || size+int(n) > reuseMaxBody {
				return p, errReuse
			}
			size += int(n)
			p.ops = append(p.ops, reuseOp{int(at), int(n)})
		} else {
			literals++
			size++
			b := reuseNumber(raw)
			if literals > 512 || b < 0 || b > 255 || size > reuseMaxBody {
				return p, errReuse
			}
			p.ops = append(p.ops, reuseOp{int(b), 0})
		}
	}
	return p, nil
}

func (p reuseProgram) restore(remote []byte) ([]byte, error) {
	y, ok := reuseParts(remote)
	if !ok || reuseSHA(remote) != p.remote {
		return nil, errReuse
	}
	body := remote[y.lo:y.hi]
	out := make([]byte, 0, reuseMaxBody)
	for _, op := range p.ops {
		if op.n == 0 {
			out = append(out, byte(op.at))
			continue
		}
		if op.at+op.n > len(body) {
			return nil, errReuse
		}
		out = append(out, body[op.at:op.at+op.n]...)
	}
	delta := len(out) - len(body)
	last := len(remote) - max(0, delta)
	if delta < -4096 || delta > 4096 || last < y.end {
		return nil, errReuse
	}
	local := bytes.Clone(remote)
	if p.flip {
		signature := uint32(reuseLittle)
		if binary.BigEndian.Uint32(remote[y.lo-4:]) == reuseLittle {
			signature = reuseBig
		}
		binary.BigEndian.PutUint32(local[y.lo-4:], signature)
	}
	binary.BigEndian.PutUint16(local[y.lo-12:], uint16(len(out)+12))
	copy(local[y.lo:], out)
	copy(local[y.lo+len(out):], remote[y.hi:last])
	if reuseSHA(local) != p.local {
		return nil, errReuse
	}
	if _, _, err := reuseProof(local, remote); err != nil {
		return nil, err
	}
	return local, nil
}

// RestoreJPEG verifies both digests and the byte-for-byte metadata-only proof.
// It never modifies the input or returns an unverified partial reconstruction.
func RestoreJPEG(remote []byte, recipe Row, localSHA1 string) ([]byte, error) {
	p, err := reuseCompile(recipe, localSHA1)
	if err != nil {
		return nil, err
	}
	return p.restore(remote)
}

// VerifyReusePin is operator-only. Caller supplies a trusted host pin and live
// binding/claim callbacks, never request parameters. A fresh complete scan must
// prove one unclaimed remote tuple, with no competing local checksum. Recheck
// state, root pin and exact provider versions on both sides of full readback.
// This verifier cannot create an album, publish a receipt or grant a lease.
func VerifyReusePin(ctx context.Context, lookup *TargetedLookup, q Query, pin Row, binding func() (Target, AlbumData, error), claims func() *Claims) (provider.Item, error) {
	var zero provider.Item
	id, _ := pin["remoteItemId"].(string)
	etag, _ := pin["eTag"].(string)
	ctag, _ := pin["cTag"].(string)
	recipe, _ := pin["recipe"].(Row)
	program, err := reuseCompile(recipe, q.SHA1)
	if lookup == nil || ctx.Err() != nil || err != nil || len(pin) != 8 || q.Size <= 0 || q.Size > MaxReuseBytes ||
		!validProviderID(id) || !validTag(etag) || !validTag(ctag) || reuseNumber(pin["size"]) != q.Size ||
		pin["queryHash"] != digestTuple(q.AlbumLocalFile, q.FileName, q.SHA1, q.Size) ||
		pin["localSha1"] != q.SHA1 || pin["remoteSha1"] != program.remote {
		return zero, errReusePin
	}
	remote := q
	remote.SHA1 = program.remote
	plan := lookupPlan{l: lookup, q: remote, binding: binding, claims: claims, rejectSHA1: q.SHA1}
	if plan.prepare() != nil || plan.target.FolderID == "" || plan.local != nil || plan.pins[id] != "" {
		return zero, errReusePin
	}
	_, owned := plan.index.owner[id]
	_, claimed := plan.index.content[lookupContent{q.SHA1, q.Size}]
	if owned || claimed {
		return zero, errReusePin
	}
	e, err := plan.run(ctx)
	matches := func(it provider.Item) bool {
		return it.ItemID == id && it.ETag == etag && it.CTag == ctag &&
			(it.SHA1Source == "" || it.SHA1Source == "graph" || it.SHA1Source == "provider")
	}
	if err != nil || !matches(e.hit) {
		return zero, errReusePin
	}
	r, status, _, failure := lookup.provider.OpenContent(ctx, id, "")
	if failure != nil || r == nil || status != 200 {
		if r != nil {
			r.Close()
		}
		return zero, errReusePin
	}
	raw, err := io.ReadAll(io.LimitReader(r, q.Size+1))
	if r.Close() != nil || err != nil || int64(len(raw)) != q.Size || ctx.Err() != nil {
		return zero, errReusePin
	}
	if _, err := program.restore(raw); err != nil {
		return zero, errReusePin
	}
	fresh, err := plan.statHit(ctx, id)
	if err != nil || !matches(fresh) || !plan.unchanged(plan.target, plan.data) || ctx.Err() != nil {
		return zero, errReusePin
	}
	return fresh, nil
}
