package gallery

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/huali/m2od/internal/provider"
)

type albumTestReader struct {
	rows []NativeAlbum
	err  error
}

func (r *albumTestReader) ReadAlbums() ([]NativeAlbum, error) { return r.rows, r.err }

func albumTestFixture(t *testing.T) (*AlbumMap, *State, *albumTestReader) {
	t.Helper()
	a := NativeAlbum{ServerID: "101", Name: "Café & 茶", LocalPath: "Pictures/Test", Attributes: 1}
	r := &albumTestReader{rows: []NativeAlbum{a}}
	s := &State{Albums: map[string]Row{"101": {"id": "101", "status": "custom", "fileName": a.Name, "description": `{"localFile":"PICTURES/test"}`}}}
	return NewAlbumMap(t.TempDir(), "", r), s, r
}

func boundTestAlbum(t *testing.T, m *AlbumMap, s *State) (Target, AlbumData) {
	t.Helper()
	target, before, err := m.Check(s, "101")
	if err != nil || target.FolderID != "" || target.TargetPath != "MiCloud/gallery/albums/Café & 茶" {
		t.Fatalf("initial target %+v: %v", target, err)
	}
	target.DriveID, target.FolderID = "D", "F"
	if err := m.Bind("101", target, before); err != nil {
		t.Fatal(err)
	}
	if len(before.Albums) != 0 {
		t.Fatal("mutated detached snapshot")
	}
	got, bound, err := m.Check(s, "101")
	if err != nil || got != target {
		t.Fatalf("bound target %+v: %v", got, err)
	}
	return target, bound
}

func TestAlbumMapPersistentPinsAndCAS(t *testing.T) {
	m, s, r := albumTestFixture(t)
	target, bound := boundTestAlbum(t, m, s)
	info, err := os.Lstat(m.file)
	if err != nil || info.Mode() != 0600 {
		t.Fatalf("permissions: %v %v", info, err)
	}
	raw, err := os.ReadFile(m.file)
	want := `{"version":1,"albums":{"101":{"driveId":"D","folderId":"F","displayName":"Café & 茶"}},"published":{}}` + "\n"
	if err != nil || string(raw) != want {
		t.Fatalf("non-canonical map: %s %v", raw, err)
	}
	q := Query{AlbumID: "101", AlbumLocalFile: "Pictures/Test", FileName: "a.jpg", Size: 6, SHA1: strings.Repeat("a", 40)}
	i := provider.Item{OK: true, ItemID: "I", DriveID: "D", ParentID: "F", Name: q.FileName, Path: target.TargetPath + "/" + q.FileName, Size: q.Size, SHA1: q.SHA1, ETag: `"e"`, CTag: `"c"`}
	for _, mutate := range []func(*provider.Item){
		func(r *provider.Item) { r.OK = false }, func(r *provider.Item) { r.IsFolder = true }, func(r *provider.Item) { r.ItemID = "F" },
		func(r *provider.Item) { r.DriveID = "D2" }, func(r *provider.Item) { r.ParentID = "F2" }, func(r *provider.Item) { r.Path = "elsewhere" },
		func(r *provider.Item) { r.Size++ }, func(r *provider.Item) { r.SHA1 = "" }, func(r *provider.Item) { r.ETag = "W/weak" },
		func(r *provider.Item) { r.CTag = `"*"` },
	} {
		bad := i
		mutate(&bad)
		if m.Publish(q, bad, bound) == nil {
			t.Fatalf("accepted altered receipt: %+v", bad)
		}
	}
	r.rows[0].Attributes = 17
	if m.Publish(q, i, bound) == nil {
		t.Fatal("accepted native revocation")
	}
	r.rows[0].Attributes = 1
	if err := m.Publish(q, i, bound); err != nil {
		t.Fatal(err)
	}
	if len(bound.Published) != 0 {
		t.Fatal("mutated original pins")
	}
	reopened := NewAlbumMap(m.dir, "MiCloud", r)
	_, data, err := reopened.Check(s, "101")
	pin := PublishedPin{AlbumID: "101", ID: "I", ETag: i.ETag, CTag: i.CTag}
	if err != nil || data.Published[receiptKey(q)] != pin {
		t.Fatalf("receipt not restored: %+v %v", data, err)
	}
	if m.Publish(q, i, data) == nil {
		t.Fatal("overwrote an existing receipt")
	}
	q.FileName, i.Name, i.Path = "b.jpg", "b.jpg", target.TargetPath+"/b.jpg"
	if m.Publish(q, i, data) == nil {
		t.Fatal("reused an existing item ID")
	}
	i.ItemID = "I2"
	if m.Publish(q, i, bound) == nil {
		t.Fatal("stale map replaced a newer revision")
	}
	if err := m.Publish(q, i, data); err != nil {
		t.Fatal(err)
	}
	if _, d, e := m.Check(s, "101"); e != nil || len(d.Published) != 2 {
		t.Fatalf("lost receipt: %v", e)
	}
}

func TestAlbumMapRefusesNativeAndServerRebinding(t *testing.T) {
	for _, change := range []func(*NativeAlbum){
		func(a *NativeAlbum) { a.ServerID = "102" }, func(a *NativeAlbum) { a.Name = "NUL.txt" }, func(a *NativeAlbum) { a.Name = "a/b" },
		func(a *NativeAlbum) { a.Name = "unsafe." }, func(a *NativeAlbum) { a.LocalPath = "Android/data" }, func(a *NativeAlbum) { a.LocalPath = "miui/private" },
		func(a *NativeAlbum) { a.LocalPath = "a/../b" }, func(a *NativeAlbum) { a.Attributes = 0 }, func(a *NativeAlbum) { a.Attributes = 17 },
	} {
		m, s, r := albumTestFixture(t)
		change(&r.rows[0])
		a := r.rows[0]
		s.Albums["101"]["fileName"] = a.Name
		s.Albums["101"]["description"] = Row{"localFile": a.LocalPath}
		if _, _, err := m.Check(s, "101"); err == nil {
			t.Errorf("invalid native identity accepted: %+v", a)
		}
	}
	for _, other := range []NativeAlbum{
		{ServerID: "101", Name: "other", LocalPath: "other"},
		{ServerID: "102", Name: "CAFÉ & 茶", LocalPath: "other"},
		{ServerID: "102", Name: "CAFE\u0301 & 茶", LocalPath: "other"},
		{Name: "other", LocalPath: "PICTURES/test"},
	} {
		m, s, r := albumTestFixture(t)
		r.rows = append(r.rows, other)
		if _, _, err := m.Check(s, "101"); err == nil {
			t.Errorf("native collision admitted: %+v", other)
		}
	}
	for k, v := range (Row{"status": "deleted", "id": "1000", "groupId": "102", "isHidden": true, "secretKey": "x",
		"description": `{"localFile":"elsewhere","localFile":"Pictures/Test"}`, "fileName": "other"}) {
		m, s, _ := albumTestFixture(t)
		s.Albums["101"][k] = v
		if _, _, err := m.Check(s, "101"); err == nil {
			t.Errorf("invalid server %s admitted", k)
		}
	}
	m, s, r := albumTestFixture(t)
	boundTestAlbum(t, m, s)
	s.Albums["102"] = Row{"id": "102", "status": "custom", "name": "CAFÉ & 茶"}
	if _, _, err := m.Check(s, "101"); err == nil {
		t.Fatal("server name collision admitted")
	}
	delete(s.Albums, "102")
	r.rows[0].Name = "renamed"
	s.Albums["101"]["fileName"] = "renamed"
	if _, _, err := m.Check(s, "101"); err == nil {
		t.Fatal("reassigned a pinned display name")
	}
	r.err = errors.New("unavailable")
	if _, _, err := m.Check(s, "101"); err == nil {
		t.Fatal("ignored native snapshot error")
	}
}

func TestAlbumMapTampering(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "permissions", "truncated", "oversize", "space", "missing LF", "duplicate key", "ambiguous field", "unknown field", "duplicate folder", "other drive", "folded name", "bad pin"} {
		t.Run(kind, func(t *testing.T) {
			m, s, _ := albumTestFixture(t)
			boundTestAlbum(t, m, s)
			file := m.file
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			raw := string(b)
			switch kind {
			case "symlink":
				if err := os.Rename(file, file+".copy"); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(file+".copy", file)
			case "hardlink":
				err = os.Link(file, file+".copy")
			case "permissions":
				err = os.Chmod(file, 0644)
			case "oversize":
				err = os.Truncate(file, albumMapLimit+1)
			default:
				switch kind {
				case "truncated":
					raw = "{"
				case "space":
					raw = strings.Replace(raw, ":1", ": 1", 1)
				case "missing LF":
					raw = strings.TrimSuffix(raw, "\n")
				case "duplicate key":
					part := `"101":{"driveId":"D","folderId":"F","displayName":"Café & 茶"}`
					raw = strings.Replace(raw, part, part+","+part, 1)
				case "ambiguous field":
					raw = strings.Replace(raw, `"driveId"`, `"\u0064riveId":"X","driveId"`, 1)
				case "unknown field":
					raw = strings.Replace(raw, `"version"`, `"extra":1,"version"`, 1)
				case "bad pin":
					raw = strings.Replace(raw, `"published":{}`, `"published":{"bad":{"albumId":"101","id":"I","eTag":"e","cTag":"c"}}`, 1)
				default:
					drive, folder, name := "D", "F2", "other"
					switch kind {
					case "duplicate folder":
						folder = "F"
					case "other drive":
						drive = "D2"
					case "folded name":
						name = "CAFÉ & 茶"
					}
					raw = strings.Replace(raw, `},"published":`, `,"102":{"driveId":"`+drive+`","folderId":"`+folder+`","displayName":"`+name+`"}},"published":`, 1)
				}
				err = os.WriteFile(file, []byte(raw), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if ValidateAlbumMap(m.dir) == nil {
				t.Fatal("readiness accepted tampered file")
			}
			if _, _, e := m.Check(s, "101"); e == nil {
				t.Fatal("tampered file accepted")
			}
		})
	}
}

func TestAlbumMapAcceptsJavaScriptReceiptOrder(t *testing.T) {
	// JavaScript serializes hash keys in insertion order, not Go's lexical order.
	head := `{"version":1,"albums":{"101":{"driveId":"D","folderId":"F","displayName":"A"}},"published":{`
	pin := func(key, id string) string {
		return `"` + key + `":{"albumId":"101","id":"` + id + `","eTag":"E","cTag":"C"}`
	}
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	raw := head + pin(b, "B") + "," + pin(a, "A") + "}}\n"
	d, err := decodeAlbumMap([]byte(raw))
	if err != nil || d.Published[b].ID != "B" || d.Published[a].ID != "A" {
		t.Fatalf("legacy receipt order: %+v %v", d, err)
	}
	for _, bad := range []string{strings.Replace(raw, a, b, 1), strings.Replace(raw, a, `\u0061`+a[1:], 1)} {
		if _, err := decodeAlbumMap([]byte(bad)); err == nil {
			t.Fatal("accepted non-canonical receipt key")
		}
	}
}

func TestAlbumMapSingleWriter(t *testing.T) {
	m, s, _ := albumTestFixture(t)
	target, before, err := m.Check(s, "101")
	if err != nil {
		t.Fatal(err)
	}
	target.DriveID, target.FolderID = "D", "F"
	lock := m.file + ".lock"
	if err := os.WriteFile(lock, []byte("held"), 0600); err != nil {
		t.Fatal(err)
	}
	if m.Bind("101", target, before) == nil {
		t.Fatal("took over stale lock")
	}
	if b, e := os.ReadFile(lock); e != nil || string(b) != "held" {
		t.Fatal("altered another writer's lock")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var ok atomic.Int64
	for range 12 {
		wg.Go(func() {
			if m.Bind("101", target, before) == nil {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("successful writers: %d", ok.Load())
	}
	if _, e := os.Lstat(lock); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("leaked lock: %v", e)
	}
}

func TestAlbumNumericKeysFollowJSOrder(t *testing.T) {
	data := AlbumData{Version: 1, Albums: map[string]AlbumPin{
		"2":  {DriveID: "D", FolderID: "F", DisplayName: "Camera"},
		"10": {DriveID: "D", FolderID: "X", DisplayName: "Videos"},
	}, Published: map[string]PublishedPin{}}
	raw, e := albumJSON(data)
	if e != nil || !strings.HasPrefix(string(raw), `{"version":1,"albums":{"2":`) {
		t.Fatal(string(raw), e)
	}
	if _, e = decodeAlbumMap(raw); e != nil {
		t.Fatal(e)
	}
	bad := `{"version":1,"albums":{"10":{"driveId":"D","folderId":"X","displayName":"Videos"},"2":{"driveId":"D","folderId":"F","displayName":"Camera"}},"published":{}}` + "\n"
	if _, e = decodeAlbumMap([]byte(bad)); e == nil {
		t.Fatal("noncanonical numeric indexes")
	}
}

func TestAlbumMapLegacyMetadata(t *testing.T) {
	seal := strings.Repeat("a", 64)
	raw := `{"version":1,"albums":{` +
		`"2":{"driveId":"D","folderId":"F1","displayName":"One","verifiedAt":1798500000000,"verifiedCount":0,"listingSeal":"` + seal + `"},` +
		`"10":{"driveId":"D","folderId":"F2","displayName":"Two","verifiedAt":"2026-12-29T10:20:30.123Z","verifiedCount":12,"listingSeal":"` + seal + `"},` +
		`"11":{"driveId":"D","folderId":"F3","displayName":"Three"}` +
		`},"published":{}}` + "\n"
	d, err := decodeAlbumMap([]byte(raw))
	if err != nil {
		t.Fatalf("expected legacy album map accepted, got %v", err)
	}
	reenc, err := albumJSON(d)
	if err != nil || string(reenc) != raw {
		t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s\nerr:  %v", reenc, raw, err)
	}
	for _, bad := range []string{
		strings.Replace(raw, `"verifiedAt":1798500000000`, `"verifiedAt":-1`, 1),
		strings.Replace(raw, `"verifiedAt":1798500000000`, `"verifiedAt":1.5`, 1),
		strings.Replace(raw, `"verifiedAt":"2026-12-29T10:20:30.123Z"`, `"verifiedAt":"not-a-date"`, 1),
		strings.Replace(raw, `"verifiedCount":0`, `"verifiedCount":-1`, 1),
		strings.Replace(raw, `"listingSeal":"`+seal+`"`, `"listingSeal":"bad"`, 1),
		strings.Replace(raw, `"displayName":"Three"`, `"displayName":"Three","extra":1`, 1),
	} {
		if _, err := decodeAlbumMap([]byte(bad)); err == nil {
			t.Fatalf("expected rejection for %s", bad)
		}
	}
}
