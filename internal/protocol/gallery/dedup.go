package gallery

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/huali/m2od/internal/provider"
)

const (
	dedupStatTTL      = 2 * time.Minute
	maxDedupStatCache = 1024
)

func buildDedupIndex(state *State) map[lookupContent][]string {
	if state == nil || len(state.Items) == 0 {
		return nil
	}
	idx := make(map[lookupContent][]string)
	for id, r := range state.Items {
		if r == nil || r["status"] != "custom" || privateRecord(r) || has(r, "_cloudpierReuse") {
			continue
		}
		gid := text(r["groupId"])
		if gid == "" || gid == "1000" || privateAlbum(state.Albums[gid]) {
			continue
		}
		sha := strings.ToLower(text(r["sha1"]))
		size := number(r["size"])
		if !validSHA1(sha) || size <= 0 {
			continue
		}
		key := lookupContent{sha, size}
		idx[key] = append(idx[key], id)
	}
	return idx
}

func (s *Service) statForDedup(ctx context.Context, itemID string, size int64, sha1 string) (provider.Item, bool) {
	if s.opt.Provider == nil {
		return provider.Item{}, false
	}
	now := s.opt.Now()
	if s.statCache != nil {
		if e, ok := s.statCache[itemID]; ok && e.expiresAt.After(now) {
			it := e.item
			if it.OK && !it.IsFolder && it.ItemID == itemID && it.Size == size && (it.SHA1 == "" || strings.EqualFold(it.SHA1, sha1)) {
				return it, true
			}
			delete(s.statCache, itemID)
		}
	}
	it, pe := s.opt.Provider.StatByID(ctx, itemID)
	if pe != nil || !it.OK || it.IsFolder || it.ItemID != itemID || it.Size != size || (it.SHA1 != "" && !strings.EqualFold(it.SHA1, sha1)) {
		return provider.Item{}, false
	}
	if s.statCache == nil || len(s.statCache) >= maxDedupStatCache {
		s.statCache = make(map[string]dedupStatEntry)
	}
	s.statCache[itemID] = dedupStatEntry{item: it, expiresAt: now.Add(dedupStatTTL)}
	return it, true
}

// instantDedup implements official MiCloud SHA-1 deduplication for active,
// non-private items already stored in gallery/state.json. Same-album matches
// return the existing item read-only; cross-album matches create a metadata-only
// row referencing the verified remote item or KSS blob without re-uploading.
// Deletions in this service write tombstones only and never delete remote files.
func (s *Service) instantDedup(ctx context.Context, u *pendingUpload, kind string, target Target, before AlbumData) (Row, bool, error) {
	q := u.q
	if s.state == nil || s.claimsErr != nil || (s.claims != nil && s.claims.blocked[q.AlbumID]) || !s.intentIs("") {
		return nil, false, nil
	}
	shaLower := strings.ToLower(q.SHA1)
	rawIDs := s.dedupIndex[lookupContent{shaLower, q.Size}]
	if len(rawIDs) == 0 {
		return nil, false, nil
	}
	ids := make([]string, 0, len(rawIDs))
	for _, id := range rawIDs {
		r := s.state.Items[id]
		if r != nil && text(r["type"]) == kind {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, false, nil
	}
	if len(ids) > 1 {
		slices.Sort(ids)
	}
	var sameName, sameAlbum, crossAlbum Row
	foldedTarget := fold(q.FileName)
	for _, id := range ids {
		r := s.state.Items[id]
		if !validProviderID(text(r["_cloudpierItemId"])) && !(text(r["_fileId"]) != "" && s.opt.Blobs != nil) {
			continue
		}
		gid := text(r["groupId"])
		switch {
		case gid == q.AlbumID && fold(text(r["fileName"])) == foldedTarget:
			if sameName == nil {
				sameName = r
			}
		case gid == q.AlbumID:
			if sameAlbum == nil {
				sameAlbum = r
			}
		default:
			if crossAlbum == nil {
				crossAlbum = r
			}
		}
	}
	chosen := sameName
	if chosen == nil {
		chosen = sameAlbum
	}
	if chosen == nil {
		if s.claims != nil {
			if _, hasName := s.claims.named[lookupName{q.AlbumID, foldedTarget}]; hasName {
				for _, r := range s.state.Items {
					if r == nil || text(r["groupId"]) != q.AlbumID || fold(text(r["fileName"])) != foldedTarget {
						continue
					}
					matchesContent := r["status"] == "custom" &&
						!privateRecord(r) &&
						!has(r, "_cloudpierReuse") &&
						q.AlbumID != "" && q.AlbumID != "1000" &&
						!privateAlbum(s.state.Albums[q.AlbumID]) &&
						text(r["type"]) == kind &&
						strings.EqualFold(text(r["sha1"]), q.SHA1) &&
						number(r["size"]) == q.Size
					if !matchesContent {
						return nil, false, nil
					}
				}
			}
		}
		chosen = crossAlbum
	}
	if chosen == nil {
		return nil, false, nil
	}
	backingKey, backingVal := "", ""
	if itemID := text(chosen["_cloudpierItemId"]); validProviderID(itemID) {
		if _, ok := s.statForDedup(ctx, itemID, q.Size, q.SHA1); !ok {
			return nil, false, nil
		}
		backingKey, backingVal = "_cloudpierItemId", itemID
	} else if fileID := text(chosen["_fileId"]); fileID != "" && s.opt.Blobs != nil {
		bf, err := s.opt.Blobs.GetFile(ctx, fileID)
		if err != nil || !validBlob(bf, fileID) || bf.Size != q.Size || !strings.EqualFold(bf.SHA1, q.SHA1) {
			return nil, false, nil
		}
		backingKey, backingVal = "_fileId", fileID
	} else {
		return nil, false, nil
	}
	guard := func() error {
		if ctx.Err() != nil || !s.intentIs("") {
			return errPaused
		}
		live, after, err := s.binding(q.AlbumID)
		if err != nil || live != target || !sameMap(before, after) {
			return errPaused
		}
		return nil
	}
	if guard() != nil {
		return nil, false, errPaused
	}
	if text(chosen["groupId"]) == q.AlbumID {
		return s.formatItem(chosen, s.thumbnailFiles(ctx)), false, nil
	}
	id := s.nextID()
	if id == "" || s.state.Items[id] != nil {
		return nil, false, errPaused
	}
	row := maps.Clone(u.draft)
	row["id"] = id
	row[backingKey] = backingVal
	row["_dedupMatchType"] = "sha1_reuse"
	row["dateModified"] = s.opt.Now().UnixMilli()
	tx := s.begin()
	tx.upsert(row, false)
	if err := s.save(ctx, tx, guard); err != nil {
		return nil, tx.writeAttempted, err
	}
	return s.formatItem(row, s.thumbnailFiles(ctx)), true, nil
}
