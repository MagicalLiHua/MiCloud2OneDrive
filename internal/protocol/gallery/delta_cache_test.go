package gallery

import (
	"os"
	"testing"

	"github.com/huali/m2od/internal/provider"
)

func TestDeltaDiskCacheRoundTripAndGuards(t *testing.T) {
	dir := t.TempDir()
	entry := &folderDeltaCache{
		driveID:   "drive1",
		folderID:  "folder1",
		path:      "MiCloud/gallery/albums/Test",
		deltaLink: "https://graph.microsoft.com/v1.0/drives/drive1/items/folder1/delta?token=abc",
		items: map[string]provider.Item{
			"item1": {OK: true, ItemID: "item1", DriveID: "drive1", ParentID: "folder1", Name: "a.jpg", Size: 10, ETag: "e1", CTag: "c1"},
		},
	}
	saveDeltaDisk(dir, "11", entry)
	got := loadDeltaDisk(dir, "11", "drive1", "folder1", entry.path)
	if got == nil || got.deltaLink != entry.deltaLink || len(got.items) != 1 {
		t.Fatalf("expected persisted delta cache, got %+v", got)
	}
	// Wrong folder or path must miss cleanly.
	if loadDeltaDisk(dir, "11", "drive1", "other", entry.path) != nil {
		t.Fatal("accepted mismatched folderID")
	}
	// Loose permissions must be rejected.
	p := deltaCachePath(dir, "11")
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if loadDeltaDisk(dir, "11", "drive1", "folder1", entry.path) != nil {
		t.Fatal("accepted world-readable delta cache")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	removeDeltaDisk(dir, "11")
	if loadDeltaDisk(dir, "11", "drive1", "folder1", entry.path) != nil {
		t.Fatal("cache remained after remove")
	}
}
