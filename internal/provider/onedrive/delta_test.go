package onedrive

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/provider"
)

func TestDeltaFolderBaselineIncrementalMoveAndReset(t *testing.T) {
	const (
		driveID  = "0123456789ABCDEF"
		folderID = "0123456789ABCDEF!100"
	)
	pageURL := testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/delta?$skiptoken=p2"
	delta1 := testGraphURL + "/v1.0/drives('" + driveID + "')/items('" + folderID + "')/delta?token=t1"
	delta2 := testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/delta?token=t2"
	delta3 := testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/delta?token=t3"

	step := 0
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		step++
		switch step {
		case 1:
			if !strings.Contains(r.URL.RawQuery, "%24top=999") && !strings.Contains(r.URL.RawQuery, "$top=999") {
				t.Fatalf("expected $top=999, got %s", r.URL.RawQuery)
			}
			// Root itself, one direct child, one nested grandchild (ignored).
			fmt.Fprintf(w, `{"value":[
				{"id":%q,"name":"Cam","folder":{},"parentReference":{"id":"root","driveId":%q}},
				{"id":"pic1","name":"a.jpg","size":10,"eTag":"e1","cTag":"c1","file":{"hashes":{"sha1Hash":"%s"}},"parentReference":{"id":%q,"driveId":%q,"path":"/drive/root:/MiCloud/gallery/albums/Cam"}},
				{"id":"nested","name":"n.jpg","size":5,"eTag":"en","cTag":"cn","file":{},"parentReference":{"id":"sub","driveId":%q}}
			],"@odata.nextLink":%q}`, folderID, driveID, strings.Repeat("A", 40), folderID, driveID, driveID, pageURL)
		case 2:
			fmt.Fprintf(w, `{"value":[
				{"id":"pic2","name":"b.jpg","size":20,"eTag":"e2","cTag":"c2","file":{"hashes":{"sha1Hash":"%s"}},"parentReference":{"id":%q,"driveId":%q,"path":"/drive/root:/MiCloud/gallery/albums/Cam"}}
			],"@odata.deltaLink":%q}`, strings.Repeat("b", 40), folderID, driveID, delta1)
		case 3:
			// pic1 deleted, pic2 moved out to another parent, pic3 added.
			fmt.Fprintf(w, `{"value":[
				{"id":"pic1","deleted":{}},
				{"id":"pic2","name":"b.jpg","parentReference":{"id":"other","driveId":%q}},
				{"id":"pic3","name":"c.jpg","size":30,"eTag":"e3","cTag":"c3","file":{"hashes":{"sha1Hash":"%s"}},"parentReference":{"id":%q,"driveId":%q}}
			],"@odata.deltaLink":%q}`, driveID, strings.Repeat("c", 40), folderID, driveID, delta2)
		case 4:
			// Expired delta token -> HTTP 410 -> transparent reset to fresh baseline.
			w.WriteHeader(http.StatusGone)
			io.WriteString(w, `{"error":{"code":"resyncRequired"}}`)
		case 5:
			fmt.Fprintf(w, `{"value":[
				{"id":"pic4","name":"d.jpg","size":40,"eTag":"e4","cTag":"c4","file":{"hashes":{"sha1Hash":"%s"}},"parentReference":{"id":%q,"driveId":%q}}
			],"@odata.deltaLink":%q}`, strings.Repeat("d", 40), folderID, driveID, delta3)
		default:
			t.Fatalf("unexpected request step=%d url=%s", step, r.URL.String())
		}
	}, Options{})

	req := provider.FolderRequest{DriveID: driveID, TargetParentID: folderID, TargetPath: "MiCloud/gallery/albums/Cam"}
	res1, pe := c.DeltaFolder(t.Context(), req, "", 999)
	if pe != nil || !res1.Reset || len(res1.Items) != 2 || res1.DeltaLink != delta1 {
		t.Fatalf("baseline failed: res=%+v err=%v", res1, pe)
	}
	res2, pe := c.DeltaFolder(t.Context(), req, res1.DeltaLink, 999)
	if pe != nil || res2.Reset || len(res2.Items) != 1 || res2.Items[0].ItemID != "pic3" || len(res2.DeletedIDs) != 2 || res2.DeltaLink != delta2 {
		t.Fatalf("incremental failed: res=%+v err=%v", res2, pe)
	}
	res3, pe := c.DeltaFolder(t.Context(), req, res2.DeltaLink, 999)
	if pe != nil || !res3.Reset || len(res3.Items) != 1 || res3.Items[0].ItemID != "pic4" || res3.DeltaLink != delta3 {
		t.Fatalf("410 reset failed: res=%+v err=%v", res3, pe)
	}
}

func TestValidDeltaLinkRejectsUnsafeURLs(t *testing.T) {
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {}, Options{})
	const (
		driveID  = "0123456789ABCDEF"
		folderID = "0123456789ABCDEF!100"
	)
	for _, bad := range []string{
		"https://evil.invalid/v1.0/drives/" + driveID + "/items/" + folderID + "/delta?token=1",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/children?token=1",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/delta?evil=1",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/other/delta?token=1",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/..%2f" + folderID + "/delta?token=1",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/delta?token=1#frag",
	} {
		if c.validDeltaLink(bad, folderID, driveID) {
			t.Fatalf("accepted invalid deltaLink: %s", bad)
		}
	}
}
