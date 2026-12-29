package appbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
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

func TestPendingUploadRestart(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.call("start", nil, 200)
	meta := obj{"pkgName": "p", "filePath": "f", "sha1": sha("data"), "size": 4}
	req := obj{"fileMeta": meta}
	id := f.call("request_upload", req, 200)["uploadId"].(string)
	f.call("request_upload", req, 409)
	_, err := f.Blobs.AcceptUploadStream(ctx, id, strings.NewReader("data"))
	must(t, err)
	f.call("request_upload", req, 409)

	f.Handler = NewAppBackupV2(f.m, ledger.NewBlobEngine(f.m, t.TempDir()))
	meta["sha1"] = sha("else")
	f.call("request_upload", req, 409)
	meta["sha1"] = sha("data")
	meta["size"] = 5
	f.call("request_upload", req, 409)
	meta["size"] = 4
	f.m.reject = true
	f.call("request_upload", req, 409)
	if f.Blobs.SessionCount() != 0 || !strings.Contains(string(f.m.docs[StatePath]), id) {
		t.Fatal("failed replacement leaked a session or lost the old pending record")
	}
	f.m.reject = false
	next := f.call("request_upload", req, 200)["uploadId"].(string)
	if id == next || strings.Contains(string(f.m.docs[StatePath]), id) {
		t.Fatal("orphan was not replaced")
	}
	f.call("upload_commit", obj{"uploadId": id}, 409)
	_, err = f.Blobs.AcceptUploadStream(ctx, next, strings.NewReader("data"))
	must(t, err)
	// Failed catalog save leaves a retryable engine receipt, not an orphan.
	f.m.reject = true
	f.call("upload_commit", obj{"uploadId": next}, 409)
	f.m.reject = false
	f.call("request_upload", req, 409)
	f.call("upload_commit", obj{"uploadId": next}, 200)
	f.call("total/task/operate", nil, 200)
}

func TestDrainCancellationDoesNotChargeFailure(t *testing.T) {
	m := setup(t).m
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	q := NewBackupCleanupQueue(m, func(context.Context, string) (bool, error) {
		calls++
		cancel()
		return false, ErrPermanent
	})
	q.QuarantineAfter = 1
	_, err := q.Enqueue(ctx, CleanupBatch{Pruned: []string{strings.Repeat("a", 64)}, Candidates: []string{sha("held")}})
	must(t, err)
	before := string(m.docs[CleanupPath])
	for range 2 {
		stats, err := q.Drain(ctx, 2)
		if !errors.Is(err, context.Canceled) || stats != (DrainResult{}) || calls != 1 || string(m.docs[CleanupPath]) != before {
			t.Fatal(stats, err, calls)
		}
	}
}

func TestCleanupQuarantineSurvivesReplay(t *testing.T) {
	ctx := t.Context()
	m := setup(t).m
	count := 0
	q := NewBackupCleanupQueue(m, func(context.Context, string) (bool, error) {
		count++
		return false, fmt.Errorf("remove: %w", ErrPermanent)
	})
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

func TestRequiredTicketNeedsRecoverableTarget(t *testing.T) {
	f := setup(t)
	workID := f.call("start", nil, 200)["workingId"]
	before := string(f.m.docs[StatePath])
	for _, req := range []obj{
		{"workingId": workID, "fileMeta": obj{"filePath": "f"}},
		{"backupId": workID, "fileMeta": obj{"fileType": "apk"}},
		{"fileMeta": obj{"pkgName": "p"}},
		{"fileMeta": obj{"pkgName": "p", "filePath": " "}},
	} {
		f.call("request_upload", req, 400)
	}
	if f.Blobs.SessionCount() != 0 || string(f.m.docs[StatePath]) != before {
		t.Fatal("incomplete target reserved a ticket or changed the catalog")
	}
	f.Handler = NewAppBackupV2(f.m, ledger.NewBlobEngine(f.m, t.TempDir()))
	f.put("p", "f", "data")
	f.call("total/task/operate", nil, 200)
	f.call("start", nil, 200)
	f.call("request_upload", obj{"fileMeta": obj{"pkgName": "p", "fileType": "apk"}}, 200)
}
