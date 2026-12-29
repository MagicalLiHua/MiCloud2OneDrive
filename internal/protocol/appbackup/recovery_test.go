package appbackup

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
)

// Preserve a legacy inline generation before switching the device to a
// manifest catalog, even if it has no activeBackupId.
func TestLegacyMigrationAndExplicitSelection(t *testing.T) {
	f := setup(t)
	fid := f.put("example", "data", "one")
	ctx := t.Context()
	b, e := f.Blobs.GetFile(ctx, fid)
	must(t, e)
	var state document
	must(t, json.Unmarshal(f.m.docs[StatePath], &state))
	d := state.Devices["default-device"]
	d.Packages = packages{"example": {Name: "example", Files: []file{{FileID: fid, BlobInfo: b.BlobInfo, FilePath: "data"}}}}
	d.Size = b.Size
	state.Working = map[string]*work{}
	if e := f.m.PutJSONAtomic(ctx, StatePath, state); e != nil {
		t.Fatal(e)
	}
	legacy := f.call("all_backups", nil, 200)["backupList"].([]obj)[0]
	next := f.generation("new")
	if next["backupId"] != int64(2) {
		t.Fatal(next)
	}
	id := legacy["snapshotId"].(string)
	if len(f.m.docs[manifestPath(id)]) == 0 {
		t.Fatal("missing migration")
	}
	f.call("request_download", obj{"fileId": fid, "snapshotId": id}, 200)
	must(t, json.Unmarshal(f.m.docs[StatePath], &state))
	state.Devices["default-device"].Active = 42
	if e := f.m.PutJSONAtomic(ctx, StatePath, state); e != nil {
		t.Fatal(e)
	}
	f.call("restore", nil, 409)
	f.call("restore", obj{"backupId": "1"}, 200)
}
func TestCleanupQuarantineSurvivesReplay(t *testing.T) {
	ctx := t.Context()
	m := setup(t).m
	count := 0
	q := NewBackupCleanupQueue(m, func(context.Context, string) (bool, error) { count++; return false, ErrPermanent })
	now := int64(50)
	q.Clock = func() int64 { return now }
	q.RetryMS = 10
	q.MaxRetryMS = 15
	batch := CleanupBatch{Pruned: []string{strings.Repeat("a", 64)}}
	for n, advance := range []int64{0, 10, 15, 999} {
		now += advance
		_, e := q.Enqueue(ctx, batch)
		must(t, e)
		stats, e := q.Drain(ctx, 1)
		must(t, e)
		if n == 2 && stats.Quarantined != 1 {
			t.Fatal(stats)
		}
	}
	if count != 3 {
		t.Fatal(count)
	}
	m.docs[CleanupPath] = []byte(strings.ReplaceAll(string(m.docs[CleanupPath]), "quarantined", "missing"))
	if _, e := q.Drain(ctx, 1); e == nil {
		t.Fatal("malformed quarantine treated as false")
	}
}
func TestSchedulerRejectsPersistedExcludedModulesAndRecoversLease(t *testing.T) {
	ctx := t.Context()
	m := setup(t).m
	runs := 0
	s, e := NewCloudScheduler(m, func(_ context.Context, name string) error {
		if name != "appbackup" {
			t.Fatal(name)
		}
		runs++
		return nil
	}, nil)
	must(t, e)
	now := int64(10)
	s.Clock = func() int64 { return now }
	rows := modules{}
	for _, n := range config.ExcludedPackages {
		rows[strings.ToUpper(n)] = &module{Enabled: true, Interval: 900000}
	}
	start := int64(1)
	rows["appbackup"] = &module{Enabled: true, Interval: 900000, Lease: &lease{start, 11}, Attempt: &start}
	if e := m.PutJSONAtomic(ctx, SchedulerPath, obj{"modules": rows}); e != nil {
		t.Fatal(e)
	}
	_, e = s.Tick(ctx)
	must(t, e)
	if runs != 0 {
		t.Fatal("active lease")
	}
	now = 11
	_, e = s.Tick(ctx)
	must(t, e)
	if runs != 1 {
		t.Fatal("expired lease")
	}
	m.docs[SchedulerPath] = []byte(`{"modules":{"appbackup":{"enabled":true,"intervalMs":900000}}}`)
	if _, e = s.Tick(ctx); e == nil {
		t.Fatal("missing lease fields")
	}
}
