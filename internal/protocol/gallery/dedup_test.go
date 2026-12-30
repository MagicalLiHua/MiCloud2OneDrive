package gallery

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"maps"
	"strings"
	"testing"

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
