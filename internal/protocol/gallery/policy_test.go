package gallery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
)

func TestSteadyPolicyExclusionsAndKillSwitch(t *testing.T) {
	dir := t.TempDir()
	cfg := config.GalleryConfig{Mode: "steady", ExcludedAlbumIDs: []string{"103"}, AllowChanges: true}
	p, err := NewSteadyPolicy(cfg, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ExcludedAlbumIDs[0] = "101"
	if !p.AllowChanges() || p.AllowAlbum("101") != nil {
		t.Fatal("valid album refused")
	}
	for _, id := range []string{"", "0", "-1", "01", "103", "1000", "1000000000000000000"} {
		if p.AllowAlbum(id) == nil {
			t.Fatalf("admitted %q", id)
		}
	}
	stop := filepath.Join(dir, "gallery-steady.disabled")
	for name, install := range map[string]func() error{
		"regular":          func() error { return os.WriteFile(stop, []byte("{"), 0000) },
		"dangling symlink": func() error { return os.Symlink("missing", stop) },
		"directory":        func() error { return os.Mkdir(stop, 0700) },
		"FIFO":             func() error { return syscall.Mkfifo(stop, 0600) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := install(); err != nil {
				t.Fatal(err)
			}
			if p.Active() == nil || p.AllowChanges() || p.AllowAlbum("101") == nil || p.Reserve(1) == nil {
				t.Error("sentinel did not block writes")
			}
			if err := os.Remove(stop); err != nil {
				t.Fatal(err)
			}
			if p.Active() != nil {
				t.Error("sentinel removal did not restore admission")
			}
		})
	}
	missing, _ := NewSteadyPolicy(cfg, filepath.Join(dir, "missing"), nil)
	off, err := NewSteadyPolicy(config.GalleryConfig{}, dir, nil)
	if err != nil || off.Active() == nil || missing.Active() == nil {
		t.Fatal("must fail closed without mode or data directory")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	linked, _ := NewSteadyPolicy(cfg, link, nil)
	if linked.Active() == nil {
		t.Fatal("followed symlinked data directory")
	}
}

func TestSteadyPolicyRejectsInvalidConfig(t *testing.T) {
	for _, cfg := range []config.GalleryConfig{
		{Mode: "all"}, {MaxFileBytes: -1}, {MaxFileBytes: config.HardMaxFile + 1},
		{MaxItemsPerMinute: 601}, {MaxBytesPerDay: maxSafeInteger + 1},
		{ExcludedAlbumIDs: []string{"01"}}, {ExcludedAlbumIDs: []string{"1", "1"}},
		{ExcludedAlbumIDs: make([]string, 257)},
	} {
		if _, err := NewSteadyPolicy(cfg, t.TempDir(), nil); err == nil {
			t.Fatalf("invalid config admitted: %+v", cfg)
		}
	}
}

func TestSteadySlidingWindows(t *testing.T) {
	var now int64
	cfg := config.GalleryConfig{Mode: "steady", MaxFileBytes: 6, MaxItemsPerMinute: 2, MaxBytesPerDay: 10}
	p, err := NewSteadyPolicy(cfg, t.TempDir(), func() time.Time { return time.UnixMilli(now) })
	if err != nil {
		t.Fatal(err)
	}
	if p.AllowChanges() {
		t.Fatal("mutations must require explicit opt-in")
	}
	const day = 86_400_000
	check := func(at, size int64, want bool) {
		t.Helper()
		now = at
		if got := p.Reserve(size) == nil; got != want {
			t.Fatalf("at %d size %d: allowed=%v want=%v", at, size, got, want)
		}
		if p.Active() != nil {
			t.Fatal("rate cap blocked existing upload")
		}
	}
	check(0, 7, false)
	check(0, -1, false)
	check(0, 6, true)
	check(30_000, 0, true)
	check(59_999, 1, false)
	check(60_000, 5, false)
	check(60_000, 4, true)
	check(90_000, 0, false)
	check(day-1, 1, false)
	check(day, 6, true)
	check(day+59_999, 1, false)
	check(day+60_000, 4, true)
	check(day, 1, false) // cannot roll the clock back to reset a cap
	check(2*day, 6, true)
}

func TestSteadyConcurrentAdmissionAndCompaction(t *testing.T) {
	now := time.Unix(0, 0)
	p, err := NewSteadyPolicy(config.GalleryConfig{Mode: "steady", MaxItemsPerMinute: 100}, t.TempDir(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var accepted atomic.Int64
	for range 150 {
		wg.Go(func() {
			if p.Reserve(1) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 100 {
		t.Fatalf("accepted %d", accepted.Load())
	}
	for range 10 {
		now = now.Add(time.Minute)
		for range 100 {
			if err := p.Reserve(1); err != nil {
				t.Fatal(err)
			}
		}
	}
	now = now.Add(24 * time.Hour)
	if p.Reserve(1) != nil || p.bytes != 1 || len(p.events) != 1 {
		t.Fatal("expired admissions not compacted")
	}
}

func TestSteadyRawAliases(t *testing.T) {
	p, err := NewSteadyPolicy(config.GalleryConfig{Mode: "steady"}, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sha1, md5 := strings.Repeat("ab", 20), strings.Repeat("cd", 16)
	want := Row{"groupId": "101", "id": "12", "size": 6, "sha1": sha1, "md5": md5, "fileName": "item.jpg", "resolution": "120", "uploadId": "token"}
	media := Row{"albumId": json.Number("101"), "size": "6", "sha1": strings.ToUpper(sha1), "file_name": "item.jpg"}
	if err := p.CheckAliases([]Row{media}, want, "media"); err != nil {
		t.Fatal(err)
	}
	thumb := Row{"thumbnailInfos": `[{"requestThumbMeta":{"resolution":120,"size":6}}]`}
	if err := p.CheckAliases([]Row{thumb}, want, "thumb"); err != nil {
		t.Fatal(err)
	}
	receipt := Row{"uploadId": "token", "md5": strings.ToUpper(md5), "size": 6, "sha1": sha1}
	commit := Row{"commitMetas": []any{Row{"uploadId": "token", "kssCommit": Row{"meta": "token", "commit_meta": receipt}}}}
	if err := p.CheckAliases([]Row{commit}, want, "commit"); err != nil {
		t.Fatal(err)
	}
	for _, r := range []Row{
		{"albumId": "102"}, {"albumId": []any{"101"}}, {"id": "012"}, {"itemId": true},
		{"file_name": "other.jpg"}, {"size": "06"}, {"size": "6e0"}, {"size": json.Number("6.0")},
		{"sha1": []any{sha1}}, {"md5": "ABC"}, {"resolution": []any{120}}, {"targetParentId": "F"},
		{"folderId": "x"}, {"isHidden": false}, {"secretKey": ""}, {"replaceId": nil}, {"replaceSha1": ""}, {"encryptInfo": Row{}},
		{"groupId": "101", "albumId": "101"}, {"upload_id": "token", "uploadId": "token"},
		{"kss": `{"file_meta":"other"}`}, {"commit_metas": []any{receipt, receipt}},
		{"commit_meta": `{"size":6,"\u0073ize":6}`}, {"commit_meta": Row{"md5": strings.Repeat("a", 32)}},
		{"commit_meta": Row{"replaceId": true}}, {"commit_meta": Row{"content": receipt}}, thumb,
	} {
		if err := p.CheckAliases([]Row{r}, want, "commit"); err == nil {
			t.Errorf("accepted alias: %#v", r)
		}
	}
	if p.CheckAliases([]Row{{"groupId": "101"}, media}, want, "media") != nil {
		t.Fatal("rejected identical cross-layer groupId/albumId")
	}
	if p.CheckAliases([]Row{{"groupId": "102"}, media}, want, "media") == nil {
		t.Fatal("accepted conflicting cross-layer groupId")
	}
	if p.CheckAliases([]Row{{"commit_meta": receipt}, {"commit_meta": receipt}}, want, "commit") == nil {
		t.Fatal("accepted duplicate cross-layer commit_meta")
	}
	nestedCommit := Row{"kss": Row{"file_meta": "token", "commit_metas": []any{Row{"commit_meta": receipt}}}}
	if err := p.CheckAliases([]Row{nestedCommit}, want, "commit"); err != nil {
		t.Fatalf("rejected TransferGuard nested commit_metas[0].commit_meta: %v", err)
	}
	if p.CheckAliases([]Row{{"commit_metas": []any{Row{"commit_meta": receipt}}}, {"commit_metas": []any{Row{"commit_meta": receipt}}}}, want, "commit") == nil {
		t.Fatal("accepted duplicate commit_metas")
	}
}

func TestPolicyViewDetachedAndBudgeted(t *testing.T) {
	now := time.Unix(1000, 0)
	p, err := NewSteadyPolicy(config.GalleryConfig{Mode: "steady", ExcludedAlbumIDs: []string{"123"}, MaxItemsPerMinute: 1}, t.TempDir(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	v := p.View()
	v["excludedAlbumIds"].([]string)[0] = "changed"
	if p.View()["excludedAlbumIds"].([]string)[0] != "123" || p.Reserve(0) != nil || p.View()["mode"] != "off" || p.Active() != nil {
		t.Fatal("budget or view mutation")
	}
	now = now.Add(time.Minute)
	if p.View()["mode"] != "steady" {
		t.Fatal("rate cap did not slide")
	}
}
