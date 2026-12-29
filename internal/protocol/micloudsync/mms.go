package micloudsync

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"

	"github.com/huali/m2od/internal/protocol/micloudsync/state"
)

// PartReader supplies bounded, uncached reads by provider-relative path.
// Return (nil,nil) for a missing object. StorageProvider.OpenContent instead
// takes a provider item ID, so paths must be resolved by the caller's adapter.
type PartReader interface {
	ReadPart(ctx context.Context, path string) ([]byte, error)
}

const maxMMSBytes = 1 << 20

var partID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var partHash = regexp.MustCompile(`^[a-f0-9]{64}$`)

type parts struct {
	manifest []any
	data     [][]byte
}

func validateParts(input []any) (parts, int) {
	var out parts
	if len(input) == 0 || len(input) > 32 {
		return out, 422
	}
	seenID, seenHash := map[string]bool{}, map[string]bool{}
	total := 0
	for _, v := range input {
		p := state.Map(v)
		id, _ := p["id"].(string)
		mime, _ := p["mimeType"].(string)
		hash, _ := p["sha256"].(string)
		// Only trusted binary input; never decode bytes out of a JSON string.
		data, _ := p["bytes"].([]byte)
		if !partID.MatchString(id) || !slices.Contains([]string{"image/jpeg", "image/png", "audio/amr", "audio/mp4", "video/mp4"}, mime) || len(data) == 0 || !state.Count(p["size"]) || int64(len(data)) != state.Int(p["size"]) {
			return out, 422
		}
		total += len(data)
		if total > maxMMSBytes {
			return out, 413
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != hash {
			return out, 422
		}
		if seenID[id] || seenHash[hash] {
			return out, 409
		}
		seenID[id], seenHash[hash] = true, true
		out.manifest = append(out.manifest, obj{"id": id, "mimeType": mime, "size": len(data), "sha256": hash})
		out.data = append(out.data, slices.Clone(data))
	}
	return out, 0
}

func (h *Handler) proveParts(ctx context.Context, manifest []any, input [][]byte) int {
	if h.Parts == nil {
		return 501
	}
	if len(manifest) == 0 || len(manifest) > 32 {
		return 502
	}
	rows := []any{}
	total := 0
	for i, v := range manifest {
		meta := state.Map(v)
		digest, _ := meta["sha256"].(string)
		if !partHash.MatchString(digest) || len(meta) != 4 {
			return 502
		}
		path := "sync/mms-parts/" + digest
		data, e := h.Parts.ReadPart(ctx, path)
		if e != nil {
			return 502
		}
		if data == nil && input != nil {
			if err := h.Store.PutBytes(ctx, path, input[i], ""); err != nil {
				return 502
			}
			data, e = h.Parts.ReadPart(ctx, path)
			if e != nil {
				return 502
			}
		}
		total += len(data)
		if total > maxMMSBytes {
			return 502
		}
		rows = append(rows, state.Merge(meta, obj{"bytes": data}))
	}
	if _, code := validateParts(rows); code != 0 {
		return 502
	}
	return 0
}
