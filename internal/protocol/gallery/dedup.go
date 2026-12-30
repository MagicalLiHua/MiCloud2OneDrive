package gallery

import (
	"context"
	"maps"
	"slices"
	"strings"
)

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
	ids := make([]string, 0, 4)
	var sameName, sameAlbum, crossAlbum Row
	nameConflict := false
	for id, r := range s.state.Items {
		if r == nil {
			continue
		}
		gid := text(r["groupId"])
		sameFolderName := gid == q.AlbumID && fold(text(r["fileName"])) == fold(q.FileName)
		matchesContent := r["status"] == "custom" &&
			!privateRecord(r) &&
			!has(r, "_cloudpierReuse") &&
			gid != "" && gid != "1000" &&
			!privateAlbum(s.state.Albums[gid]) &&
			text(r["type"]) == kind &&
			strings.EqualFold(text(r["sha1"]), q.SHA1) &&
			number(r["size"]) == q.Size
		if sameFolderName && !matchesContent {
			nameConflict = true
		}
		if matchesContent {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, false, nil
	}
	slices.Sort(ids)
	for _, id := range ids {
		r := s.state.Items[id]
		if !validProviderID(text(r["_cloudpierItemId"])) && !(text(r["_fileId"]) != "" && s.opt.Blobs != nil) {
			continue
		}
		gid := text(r["groupId"])
		switch {
		case gid == q.AlbumID && fold(text(r["fileName"])) == fold(q.FileName):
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
		if nameConflict {
			return nil, false, nil
		}
		chosen = crossAlbum
	}
	if chosen == nil {
		return nil, false, nil
	}
	backingKey, backingVal := "", ""
	if itemID := text(chosen["_cloudpierItemId"]); validProviderID(itemID) {
		if s.opt.Provider == nil {
			return nil, false, nil
		}
		it, pe := s.opt.Provider.StatByID(ctx, itemID)
		if pe != nil || !it.OK || it.IsFolder || it.ItemID != itemID || it.Size != q.Size || (it.SHA1 != "" && !strings.EqualFold(it.SHA1, q.SHA1)) {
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
