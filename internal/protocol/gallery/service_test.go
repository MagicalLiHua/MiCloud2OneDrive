package gallery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
)

type galleryFixture struct {
	t             *testing.T
	state         Row
	service       *Service
	cfg           config.Config
	native        []NativeAlbum
	now           time.Time
	reads, writes int
	fail          bool
}

func (g *galleryFixture) Read(context.Context) (Row, error) { g.reads++; return g.state, nil }
func (g *galleryFixture) Write(_ context.Context, state Row, _ []Row, guard func() error) error {
	if err := guard(); err != nil {
		return err
	}
	if g.fail {
		return errors.New("write failed")
	}
	g.writes++
	g.state = state
	return nil
}
func (g *galleryFixture) ReadAlbums() ([]NativeAlbum, error) { return g.native, nil }
func newGalleryFixture(t *testing.T) *galleryFixture {
	cfg := config.Default(t.TempDir())
	cfg.Gallery.Mode = "steady"
	cfg.Gallery.AllowChanges = true
	cfg.Gallery.MaxFileBytes = 16 << 20
	g := &galleryFixture{t: t, cfg: cfg, now: time.Unix(1000, 0)}
	g.native = []NativeAlbum{{ServerID: "11", Name: "Camera", LocalPath: "DCIM/Camera", Attributes: 1}, {ServerID: "22", Name: "Videos", LocalPath: "DCIM/Videos", Attributes: 1}}
	g.state = Row{"idCounter": 100000, "tagCounter": 2, "items": Row{}, "albums": Row{
		"11": Row{"id": "11", "groupId": "11", "type": "group", "tag": 2, "status": "custom", "fileName": "Camera", "description": Row{"localFile": "DCIM/Camera", "_path": "store-only"}, "_secret": "store-only"},
		"22": Row{"id": "22", "groupId": "22", "type": "group", "tag": 1, "status": "custom", "fileName": "Videos", "description": `{"localFile":"DCIM/Videos"}`},
	}, "thumbnails": Row{}, "setting": Row{"_private": "store-only"}}
	return g
}
func (g *galleryFixture) open(options Options) {
	g.t.Helper()
	options.Config, options.Now, options.Store, options.AlbumReader = g.cfg, func() time.Time { return g.now }, g, g
	s, err := NewService(options)
	if err != nil {
		g.t.Fatal(err)
	}
	g.service = s
	g.t.Cleanup(func() {
		if e := s.Shutdown(); e != nil {
			g.t.Error(e)
		}
	})
}
func (g *galleryFixture) call(method, sub string, p Row, want int) Row {
	g.t.Helper()
	r, handled := g.service.Handle(g.t.Context(), method, prefix+"/user"+sub, p, "http://127.0.0.1:16888")
	if !handled || r.StatusCode != want {
		g.t.Fatalf("%s %s expected %d, got %+v", method, sub, want, r)
	}
	b, err := json.Marshal(r.Body)
	if err != nil || bytes.Contains(b, []byte(`"_`)) || bytes.Contains(b, []byte("store-only")) {
		g.t.Fatalf("private key leaked in %s", b)
	}
	if want != 200 {
		return r.Body
	}
	return object(r.Body["data"])
}
func (g *galleryFixture) putItem(id, group string, tag int, status string) Row {
	r := Row{"id": id, "groupId": group, "tag": tag, "status": status, "type": "image", "size": tag, "fileName": id + ".jpg", "_cloudpierItemId": "provider-" + id,
		"exifInfo": Row{"a": []any{Row{"_nested": "store-only", "x": "ok"}}}}
	object(g.state["items"])[id] = r
	return r
}
func idsOf(rows any) string {
	var ids []string
	for _, v := range array(rows) {
		ids = append(ids, text(object(v)["id"]))
	}
	return strings.Join(ids, ",")
}

func TestParseUniqueJSON(t *testing.T) {
	for _, s := range []string{
		`{"a":null,"a":0}`, `{"a":1,"\u0061":2}`, `[{"k":[{"😃":0,"\ud83d\ude03":1}]}]`,
		`{"a":{"size":1,"si\u007ae":1}}`, `{"a":1} []`, `[]]`, `{"a":}`, string([]byte{0xff}),
	} {
		if _, e := ParseUniqueJSON([]byte(s)); e == nil {
			t.Errorf("accepted %s", s)
		}
	}
	parsed, e := ParseUniqueJSON([]byte(`{"a":[{"b":"x:y"},{"b":9007199254740993}]}`))
	if e != nil || object(array(object(parsed)["a"])[1])["b"] != json.Number("9007199254740993") {
		t.Fatal(parsed, e)
	}
	for _, v := range [][]url.Values{{{"a": {"1", "2"}}}, {{"a": {"1"}}, {"a": {"1"}}}} {
		if _, e := UniqueParams(v...); e == nil {
			t.Fatal("duplicate form parameter")
		}
	}
}

func TestPullProjectionAndPrivateWire(t *testing.T) {
	g := newGalleryFixture(t)
	a := object(g.state["albums"])
	object(a["22"])["description"] = `{"localFile":"DCIM/Videos","_token":"store-only"}`
	a["33"] = Row{"id": "33", "fileName": "Hidden", "tag": 3, "description": `{"attributes":17}`}
	a["44"] = Row{"id": "44", "fileName": "Retired", "tag": 4, "status": "deleted"}
	a["1000"] = Row{"id": "1000", "tag": 5}
	g.putItem("41", "11", 6, "custom")
	g.putItem("42", "33", 7, "custom")
	g.putItem("43", "1000", 8, "custom")
	g.putItem("45", "22", 9, "custom")["isHidden"] = true
	g.open(Options{})
	p := g.call("GET", "/full/album_v2", Row{"syncId": "0", "syncTag": "19", "limit": 1}, 200)
	if p["syncAlbumId"] != "11" || p["lastPage"] != false || p["syncTag"] != "19" {
		t.Fatal(p)
	}
	p = g.call("GET", "/full/album_v2", Row{"syncId": "11"}, 200)
	if idsOf(p["albums"]) != "22" || p["lastPage"] != true {
		t.Fatal(p)
	}
	p = g.call("GET", "/full/album_v2", Row{"syncTag": "1"}, 200)
	if idsOf(p["albums"]) != "11,44" || p["syncInfo"] != "v3:4" {
		t.Fatal(p)
	}
	g.call("GET", "/full/album_v2", Row{"syncId": "1.2"}, 400)
	p = g.call("GET", "/full", Row{"returnSystemAlbum": "true"}, 200)
	if idsOf(p["content"]) != "22,11,44,41" {
		t.Fatal(p)
	}
	object(array(p["content"])[3])["id"] = "altered"
	p = g.call("GET", "/full/hide", Row{"returnHiddenType": "all", "returnSystemAlbum": true}, 200)
	if idsOf(p["content"]) != "43,45" {
		t.Fatal(p)
	}
	p = g.call("GET", "/full", Row{"returnHiddenData": true}, 200)
	if idsOf(p["content"]) != "41,42,43,45" {
		t.Fatal(p)
	}
	g.call("GET", "/setting", nil, 200)
	item := g.service.state.Items["41"]
	if item["id"] != "41" || item["_cloudpierItemId"] != "provider-41" || object(array(object(item["exifInfo"])["a"])[0])["_nested"] != "store-only" {
		t.Fatal("wire mutated state")
	}
}

func TestTrashAtomicRecoveryAndPurge(t *testing.T) {
	g := newGalleryFixture(t)
	g.putItem("41", "11", 3, "custom")
	g.putItem("42", "22", 4, "deleted")
	g.open(Options{})
	g.call("POST", "/full/41/delete", Row{"tag": "2"}, 409)
	g.call("POST", "/full/41/delete", Row{"tag": "3"}, 200)
	list := g.call("GET", "/full/deleted/list", nil, 200)
	if list["total"] != 2 || idsOf(list["content"]) != "42,41" {
		t.Fatal(list)
	}
	for _, p := range []Row{{"ids": "41,41"}, {"ids": "41", "content": []any{}}, {"content": []Row{{"id": 41}}}, {"ids": []any{41, nil}}, {"data": Row{"ids": "41"}, "ids": "42"}} {
		g.call("POST", "/full/batchpurge", p, 400)
	}
	g.call("POST", "/full/batchrecovery", Row{"content": `[{"id":"41","tag":5},{"id":42,"tag":1}]`}, 409)
	if g.writes != 1 || g.service.state.Items["41"]["status"] != "deleted" {
		t.Fatal("partial change")
	}
	g.call("POST", "/full/batchrecovery", Row{"data": Row{"content": `[{"id":"41","tag":"5"}]`}}, 200)
	if g.service.state.Items["41"]["status"] != "custom" || has(g.service.state.Items["41"], "deleteTime") {
		t.Fatal("not restored")
	}
	g.call("POST", "/full/batchpurge", Row{"ids": "42"}, 200)
	if g.service.state.Items["42"]["status"] != "purged" || g.service.state.Items["42"]["_cloudpierItemId"] != "provider-42" {
		t.Fatal("provider receipt lost")
	}
	g.call("POST", "/full/batchrecovery", Row{"ids": "42"}, 409)
	if b := g.service.Breakdown(); b.GalleryBytes != 3 || b.MediaCount != 1 || b.AlbumCount != 2 {
		t.Fatal(b)
	}
}

func TestOwnerMetadataAndLegacyRoutes(t *testing.T) {
	g := newGalleryFixture(t)
	g.putItem("41", "11", 3, "custom")
	g.open(Options{OwnerEdits: true})
	created := g.call("POST", "/full/album", Row{"content": Row{"fileName": "Pets"}}, 200)
	id := text(object(created["content"])["id"])
	g.call("POST", "/full/album/"+id+"/rename", Row{"name": "Videos"}, 409)
	g.call("POST", "/full/album/"+id, Row{"name": "Cats"}, 200)
	g.call("POST", "/full/album/"+id+"/delete", nil, 200)
	g.call("POST", "/full/album/11/delete", nil, 409)
	g.call("POST", "/full/41", Row{"content": Row{"title": "local edit", "id": 41}}, 200)
	g.call("POST", "/full/image/41/hide/move", nil, 200)
	if idsOf(g.call("GET", "/full/hide", nil, 200)["content"]) != "41" {
		t.Fatal("missing hidden row")
	}
	g.call("POST", "/full/image/41/unhide/move", Row{"toAlbumId": "11"}, 200)
	r := g.call("POST", "/full/image/41/copy", Row{"toAlbumId": "22"}, 200)
	if object(r["content"])["groupId"] != "22" || object(r["content"])["id"] == "41" {
		t.Fatal(r)
	}
	g.call("POST", "/setting", Row{"content": Row{"itemList": []Row{{"name": "test"}}}}, 200)
	g.call("GET", "/cardinfo", Row{"syncTag": "9223372036854775808"}, 400)
	g.call("GET", "/cardinfo", Row{"syncTag": "9223372036854775807"}, 200)
	for _, p := range []string{"/upgrade", "/privilege/info", "/profile/basic", "/scene/config", "/share/album/changes"} {
		g.call("GET", p, nil, 200)
	}
	for path, code := range map[string]int{"/mic/gallery/v2.1/user/full_v2": 501, "/mic/gallery/share/v2/a": 200, "/mic/gallery/face/v1/a": 200, "/mic/gallery/search/v1/a": 200, "/mic/gallery/virtual/v1/a": 200} {
		r, h := g.service.Handle(t.Context(), "GET", path, nil, "")
		if !h || r.StatusCode != code {
			t.Fatal(path, r)
		}
	}
	v, h := g.service.Handle(t.Context(), "POST", "/mic/gallery/virtual/v1/media/sync", Row{"type": "PEOPLE_MEDIA", "syncToken": "cursor", "limit": 10}, "")
	if !h || v.StatusCode != 200 || object(v.Body["data"])["syncToken"] != "cursor" {
		t.Fatal(v)
	}
}

func TestSteadyGuardsRejectBadParameters(t *testing.T) {
	g := newGalleryFixture(t)
	g.putItem("41", "11", 3, "custom")
	g.open(Options{})
	g.call("POST", "/full/album", Row{"fileName": "New"}, 503)
	g.call("POST", "/full/image/41/hide/move", nil, 503)
	for _, p := range []Row{{"content": `{"groupId":"11","group\u0049d":11}`}, {"data": Row{"content": Row{}}, "content": Row{}}, {"id": 41, "content": Row{"id": 41}}, {"content": Row{"isHidden": false, "title": "test"}}} {
		g.call("POST", "/full/41", p, 400)
	}
	g.call("POST", "/full", Row{"content": Row{"encryptInfo": Row{"key": 1}}}, 422)
	g.call("POST", "/full", Row{"replaceId": false}, 501)
	g.call("POST", "/full/41", Row{"data": `{"content":{"replaceSha1":"anything"}}`}, 501)
	g.call("POST", "/full/41", Row{"groupId": "22", "title": "test"}, 400)
	g.call("POST", "/full/41", Row{"title": "updated"}, 200)
	g.native[0].Attributes = 17
	g.call("POST", "/full/41/delete", nil, 503)
	if g.writes != 1 {
		t.Fatal(g.writes)
	}
}

func TestWriteRollbackAndConcurrentSamples(t *testing.T) {
	g := newGalleryFixture(t)
	g.putItem("41", "11", 3, "custom")["type"] = "video"
	g.open(Options{})
	g.fail = true
	g.call("POST", "/full/video/41/delete", nil, 503)
	g.fail = false
	g.call("GET", "/full", nil, 200)
	if g.service.state.Items["41"]["status"] != "custom" {
		t.Fatal("failed write leaked")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 150 {
				snap := g.service.DashboardSnapshot()
				if !reflect.DeepEqual(g.service.Breakdown(), Breakdown{GalleryBytes: 3, AlbumCount: 2, MediaCount: 0, VideoCount: 1}) {
					t.Error("bad counts")
				}
				delete(object(snap["items"]), "41")
			}
		})
	}
	for i := range 15 {
		g.call("POST", "/full/41", Row{"title": fmt.Sprint(i)}, 200)
	}
	wg.Wait()
	if !active(g.service.state.Items["41"]) {
		t.Fatal("snapshot mutated live state")
	}
}

func TestDisabledBeforeRead(t *testing.T) {
	g := newGalleryFixture(t)
	g.open(Options{})
	if err := os.Symlink("absent", filepath.Join(g.cfg.DataDir, "gallery-steady.disabled")); err != nil {
		t.Fatal(err)
	}
	g.call("POST", "/full", nil, 503)
	if g.reads != 0 {
		t.Fatal("read despite kill switch")
	}
}

func TestContentReferenceOnlyAvailableToHost(t *testing.T) {
	g := newGalleryFixture(t)
	g.putItem("41", "11", 3, "custom")
	g.putItem("42", "1000", 4, "custom")
	g.open(Options{})
	ref, e := g.service.ResolveProviderItem(t.Context(), "41")
	if e != nil || ref.ItemID != "provider-41" || ref.Size != 3 {
		t.Fatal(ref, e)
	}
	raw, _ := json.Marshal(ref)
	if string(raw) != "{}" {
		t.Fatal("provider info visible on wire")
	}
	if _, e = g.service.ResolveProviderItem(t.Context(), "42"); e == nil {
		t.Fatal("hidden provider item was public")
	}
	g.call("GET", "/full/42/storage", nil, 404)
}

func TestKSSStorageAndPlayInfoBindings(t *testing.T) {
	const key = "fid_aaaaaaaaaaaaaaaaaaaaaaaa"
	info := ledger.BlobInfo{Size: 33, SHA1: strings.Repeat("a", 40), MD5: strings.Repeat("b", 32)}
	b := testBlobs{key: &ledger.BlobFile{FileID: key, BlobInfo: info}}
	g := newGalleryFixture(t)
	it := g.putItem("41", "11", 1, "custom")
	delete(it, "_cloudpierItemId")
	delete(it, "size")
	it["type"] = "video"
	it["_fileId"] = key
	g.open(Options{Blobs: b})
	check := func(status int) {
		t.Helper()
		for _, sub := range []string{"/full/41/storage", "/full/video/41/playinfo"} {
			out := g.call("GET", sub, nil, status)
			if status != 200 {
				continue
			}
			verify := func(meta Row) {
				t.Helper()
				if number(meta["size"]) != info.Size || meta["sha1"] != info.SHA1 || meta["md5"] != info.MD5 {
					t.Fatal("wrong blob metadata")
				}
			}
			verify(out)
			if strings.HasSuffix(sub, "storage") {
				verify(object(out["kss"]))
				verify(object(object(out["storage"])["kss"]))
			} else if !strings.HasSuffix(text(out["playUrl"]), "/kss/download/"+key) {
				t.Fatal("unbound playback")
			}
		}
	}
	check(200)
	b[key].FileID = "fid_bbbbbbbbbbbbbbbbbbbbbbbb"
	check(404)
	delete(b, key)
	check(404)
	b[key] = &ledger.BlobFile{FileID: key, BlobInfo: info}
	for field, bad := range (Row{"size": 34, "sha1": strings.Repeat("c", 40), "md5": strings.Repeat("c", 32), "_cloudpierItemId": "mixed"}) {
		it[field] = bad
		g.open(Options{Blobs: b})
		check(404)
		delete(it, field)
	}
	g.open(Options{})
	check(404)
}

func TestStorageJPEGReuseRequiresOriginalDigest(t *testing.T) {
	local, remote := reuseFixture(t)
	recipe, err := BuildRecipe(local, remote)
	if err != nil {
		t.Fatal("recipe setup failed")
	}
	g := newGalleryFixture(t)
	it := g.putItem("41", "11", 1, "custom")
	it["size"] = len(local)
	it["sha1"] = reuseSHA(local)
	it["_cloudpierReuse"] = recipe
	g.open(Options{})
	out := g.call("GET", "/full/41/storage", nil, 200)
	if out["sha1"] != reuseSHA(local) || object(out["kss"])["sha1"] != reuseSHA(local) {
		t.Fatal("storage did not bind the original")
	}
	it["sha1"] = reuseSHA(remote)
	g.open(Options{})
	g.call("GET", "/full/41/storage", nil, 404)
}
