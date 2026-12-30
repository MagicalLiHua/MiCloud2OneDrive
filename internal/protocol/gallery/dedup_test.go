package gallery

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/provider"
)

type dedupBlobReader struct {
	file *ledger.BlobFile
}

func (b dedupBlobReader) GetFile(_ context.Context, id string) (*ledger.BlobFile, error) {
	if b.file != nil && b.file.FileID == id {
		return b.file, nil
	}
	return nil, nil
}

func TestInstantDedupSameAlbumAndCrossAlbum(t *testing.T) {
	p := newUploadProbe(t, 128, false)
	p.g.native = append(p.g.native, NativeAlbum{ServerID: "12", Name: "Other", LocalPath: "DCIM/Other", Attributes: 1})
	p.g.state["albums"].(Row)["12"] = Row{"id": "12", "name": "Other", "status": "custom", "description": Row{"localFile": "DCIM/Other"}}
	data, err := p.g.service.albums.read()
	if err != nil {
		t.Fatal(err)
	}
	next := data
	next.Albums = maps.Clone(data.Albums)
	next.Albums["12"] = AlbumPin{DriveID: "drive", FolderID: "other_dir", DisplayName: "Other"}
	if err := p.g.service.albums.write(data, next); err != nil {
		t.Fatal(err)
	}
	p.offset = p.pin.Size
	// Add an active item in album 12 with no PublishedPin.
	srcID := "200"
	p.g.state["items"].(Row)[srcID] = Row{
		"id": srcID, "groupId": "12", "fileName": "orig.jpg", "type": "image",
		"status": "custom", "sha1": p.pin.SHA1, "size": p.pin.Size,
		"_cloudpierItemId": p.row.ItemID, "tag": int64(5),
	}
	p.g.open(Options{Provider: p, Stages: p, Journals: p.store, Intents: p.store})

	// Cross-album instant dedup creates metadata row in album 11 referencing item1 without uploading.
	res := p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": p.pin.Name, "size": p.pin.Size, "sha1": p.pin.SHA1}}, 200)
	if res["fileExists"] != true || res["uploadId"] != "" || p.put != 0 || p.g.writes != 1 {
		t.Fatalf("expected cross-album instant dedup, got %+v put=%d writes=%d", res, p.put, p.g.writes)
	}
	newID := text(object(res["content"])["id"])
	if newID == "" || newID == srcID || p.g.service.state.Items[newID]["_cloudpierItemId"] != p.row.ItemID || p.g.service.state.Items[newID]["_dedupMatchType"] != "sha1_reuse" {
		t.Fatalf("unexpected reused row: %+v", p.g.service.state.Items[newID])
	}

	// Retry in same album with same name returns existing row read-only (no extra writes).
	res2 := p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": p.pin.Name, "size": p.pin.Size, "sha1": p.pin.SHA1}}, 200)
	if res2["fileExists"] != true || text(object(res2["content"])["id"]) != newID || p.g.writes != 1 {
		t.Fatalf("expected idempotent same-name ACK, got %+v writes=%d", res2, p.g.writes)
	}

	// Same album with different filename returns existing row read-only (no extra writes).
	res3 := p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": "renamed.jpg", "size": p.pin.Size, "sha1": p.pin.SHA1}}, 200)
	if res3["fileExists"] != true || text(object(res3["content"])["id"]) != newID || p.g.writes != 1 {
		t.Fatalf("expected same-album diff-name ACK, got %+v writes=%d", res3, p.g.writes)
	}
}

func TestInstantDedupGuardsAndLegacyBlob(t *testing.T) {
	p := newUploadProbe(t, 128, false)
	sum := sha1.Sum(p.data)
	sha := hex.EncodeToString(sum[:])
	md := strings.Repeat("b", 32)
	p.g.state["albums"].(Row)["12"] = Row{"id": "12", "name": "Other", "status": "custom", "description": Row{"localFile": "DCIM/Other"}}
	p.g.state["items"].(Row)["301"] = Row{
		"id": "301", "groupId": "12", "fileName": "secret.jpg", "type": "image",
		"status": "custom", "isHidden": true, "sha1": sha, "size": int64(len(p.data)),
		"_fileId": "blob1", "tag": int64(5),
	}
	blobs := dedupBlobReader{file: &ledger.BlobFile{FileID: "blob1", BlobInfo: ledger.BlobInfo{Size: int64(len(p.data)), SHA1: sha, MD5: md}}}
	p.g.open(Options{Provider: p, Stages: p, Journals: p.store, Intents: p.store, Blobs: blobs})

	// Private row must never be deduplicated/reused.
	p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": p.pin.Name, "size": p.pin.Size, "sha1": sha}}, 503)

	// Non-private legacy blob row may be reused after Blobs.GetFile verification.
	p.g.state["items"].(Row)["302"] = Row{
		"id": "302", "groupId": "12", "fileName": "pub.jpg", "type": "image",
		"status": "custom", "sha1": sha, "size": int64(len(p.data)),
		"_fileId": "blob1", "tag": int64(6),
	}
	p.g.open(Options{Provider: p, Stages: p, Journals: p.store, Intents: p.store, Blobs: blobs})
	res := p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": p.pin.Name, "size": p.pin.Size, "sha1": sha}}, 200)
	newID := text(object(res["content"])["id"])
	if res["fileExists"] != true || p.g.service.state.Items[newID]["_fileId"] != "blob1" || p.put != 0 {
		t.Fatalf("expected legacy blob cross-album dedup, got %+v", res)
	}

	// Conflicting SHA-1 on StatByID must fail closed.
	p.g.state["items"].(Row)["303"] = Row{
		"id": "303", "groupId": "11", "fileName": "bad.jpg", "type": "image",
		"status": "custom", "sha1": strings.Repeat("c", 40), "size": int64(len(p.data)),
		"_cloudpierItemId": p.row.ItemID, "tag": int64(7),
	}
	p.offset = p.pin.Size
	p.row = provider.Item{OK: true, ItemID: p.row.ItemID, DriveID: "drive", ParentID: "parent", Name: "bad.jpg", Size: int64(len(p.data)), SHA1: strings.Repeat("d", 40), ETag: "e", CTag: "c"}
	p.g.open(Options{Provider: p, Stages: p, Journals: p.store, Intents: p.store, Blobs: blobs})
	p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": "bad.jpg", "size": p.pin.Size, "sha1": strings.Repeat("c", 40)}}, 503)
}

type countingDeltaStore struct {
	deltaCalls int
	fullCalls  int
	needBase   bool
	readRow    Row
}

func (s *countingDeltaStore) Read(context.Context) (Row, error) { return s.readRow, nil }
func (s *countingDeltaStore) Write(_ context.Context, _ Row, _ []Row, guard func() error) error {
	s.fullCalls++
	return guard()
}
func (s *countingDeltaStore) WriteDelta(_ context.Context, _, _ int64, _ []Row, guard func() error, attempt func()) (bool, error) {
	s.deltaCalls++
	if s.needBase {
		return false, nil
	}
	if err := guard(); err != nil {
		return true, err
	}
	attempt()
	return true, nil
}

func TestInstantDedupCachesStatByIDAndUsesWriteDelta(t *testing.T) {
	p := newUploadProbe(t, 128, false)
	now := time.Unix(1_700_000_000, 0)
	p.g.native = append(p.g.native,
		NativeAlbum{ServerID: "12", Name: "Other", LocalPath: "DCIM/Other", Attributes: 1},
		NativeAlbum{ServerID: "13", Name: "Third", LocalPath: "DCIM/Third", Attributes: 1},
		NativeAlbum{ServerID: "14", Name: "Fourth", LocalPath: "DCIM/Fourth", Attributes: 1},
	)
	p.g.state["albums"].(Row)["12"] = Row{"id": "12", "name": "Other", "status": "custom", "description": Row{"localFile": "DCIM/Other"}}
	p.g.state["albums"].(Row)["13"] = Row{"id": "13", "name": "Third", "status": "custom", "description": Row{"localFile": "DCIM/Third"}}
	p.g.state["albums"].(Row)["14"] = Row{"id": "14", "name": "Fourth", "status": "custom", "description": Row{"localFile": "DCIM/Fourth"}}
	data, err := p.g.service.albums.read()
	if err != nil {
		t.Fatal(err)
	}
	next := data
	next.Albums = maps.Clone(data.Albums)
	next.Albums["12"] = AlbumPin{DriveID: "drive", FolderID: "other_dir", DisplayName: "Other"}
	next.Albums["13"] = AlbumPin{DriveID: "drive", FolderID: "third_dir", DisplayName: "Third"}
	next.Albums["14"] = AlbumPin{DriveID: "drive", FolderID: "fourth_dir", DisplayName: "Fourth"}
	if err := p.g.service.albums.write(data, next); err != nil {
		t.Fatal(err)
	}
	p.offset = p.pin.Size
	p.g.state["items"].(Row)["200"] = Row{
		"id": "200", "groupId": "12", "fileName": "orig.jpg", "type": "image",
		"status": "custom", "sha1": p.pin.SHA1, "size": p.pin.Size,
		"_cloudpierItemId": p.row.ItemID, "tag": int64(5),
	}
	st := &countingDeltaStore{readRow: p.g.state}
	p.g.open(Options{Provider: p, Stages: p, Journals: p.store, Intents: p.store})
	p.g.service.opt.Store = st
	p.g.service.opt.Now = func() time.Time { return now }

	beforeStats := p.stats
	p.g.call("POST", "/full", Row{"content": Row{"groupId": "11", "fileName": "copy1.jpg", "size": p.pin.Size, "sha1": p.pin.SHA1}}, 200)
	afterFirst := p.stats
	if afterFirst-beforeStats != 1 || st.deltaCalls != 1 || st.fullCalls != 0 {
		t.Fatalf("first dedup expected 1 stat and WriteDelta only, got stats=%d delta=%d full=%d", afterFirst-beforeStats, st.deltaCalls, st.fullCalls)
	}
	// Second cross-album reuse within TTL reuses cached StatByID and still uses WriteDelta.
	p.g.call("POST", "/full", Row{"content": Row{"groupId": "13", "fileName": "copy2.jpg", "size": p.pin.Size, "sha1": p.pin.SHA1}}, 200)
	if p.stats != afterFirst || st.deltaCalls != 2 || st.fullCalls != 0 {
		t.Fatalf("expected cached StatByID hit within TTL, got stats %d -> %d delta=%d full=%d", afterFirst, p.stats, st.deltaCalls, st.fullCalls)
	}
	// After TTL expires, StatByID runs again; WriteDelta returning (false, nil) falls back to full Write.
	now = now.Add(dedupStatTTL + time.Second)
	st.needBase = true
	p.g.call("POST", "/full", Row{"content": Row{"groupId": "14", "fileName": "copy3.jpg", "size": p.pin.Size, "sha1": p.pin.SHA1}}, 200)
	if p.stats != afterFirst+1 || st.deltaCalls != 3 || st.fullCalls != 1 {
		t.Fatalf("expected StatByID refresh + Write fallback, got stats %d -> %d delta=%d full=%d", afterFirst, p.stats, st.deltaCalls, st.fullCalls)
	}
}
