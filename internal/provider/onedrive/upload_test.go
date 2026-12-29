package onedrive

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCustomRootSparseCommitAndRecovery(t *testing.T) {
	fg := newFakeGraph(t)
	fg.mu.Lock()
	fg.meta["alb1"]["parentReference"].(map[string]any)["path"] = "/drive/root:/My%20Cloud/gallery/albums"
	fg.mu.Unlock()

	// Replace only the final receipt; the underlying server still persists all data.
	// Fail the first readback so we can inspect the journal before resuming.
	unsigned := &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := graphHandler(fg.serve).RoundTrip(r)
		if err != nil {
			return nil, err
		}
		if r.Method == http.MethodPut && resp.StatusCode == http.StatusCreated {
			resp.Body.Close()
			resp.Body = io.NopCloser(strings.NewReader(`{"id":"ph-1","cTag":"\"c-final\""}`))
		} else if r.URL.Query().Get("signed") == "1" {
			resp.Header.Set("Content-Encoding", "gzip")
		}
		return resp, nil
	})}
	opts := Options{Region: config.RegionConfig{GraphBase: testGraphURL, UploadHost: testUploadHost}, Tokens: staticToken("test"),
		StateDir: t.TempDir(), AppFolderRoot: "My Cloud", HTTPClient: &http.Client{Transport: graphHandler(fg.serve)}, Unsigned: unsigned}
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{'a'}, maxPutBytes+1)
	opID := strings.Repeat("b", 64)
	pin := provider.UploadPin{DriveID: "drv1", TargetParentID: "alb1", TargetPath: "MiCloud/gallery/albums/Camera",
		Name: "big.mp4", Size: int64(len(data)), SHA1: fmt.Sprintf("%x", sha1.Sum(data))}
	if _, e := c.UploadBegin(t.Context(), opID, pin); e == nil || e.Status != 400 {
		t.Fatalf("accepted wrong root: %v", e)
	}
	pin.TargetPath = "My Cloud/gallery/albums/Camera"
	if _, e := c.UploadBegin(t.Context(), opID, pin); e != nil {
		t.Fatal(e)
	}
	if _, e := c.UploadChunk(t.Context(), opID, 0, pin.Size, data); e == nil || e.Code != "content_unverified" {
		t.Fatalf("expected encoded readback rejection, got %v", e)
	}
	s, e := c.loadUploadState(opID)
	if e != nil || s == nil || s.Phase != "verifying" || s.Session != "" || s.Receipt == nil ||
		s.Receipt.ItemID != "ph-1" || s.Receipt.CTag != `"c-final"` {
		t.Fatalf("missing durable receipt, err=%v", e)
	}
	opts.Unsigned = opts.HTTPClient
	resumed, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	fg.mu.Lock()
	fg.meta["ph-1"]["file"] = map[string]any{} // No metadata digest: verify content independently.
	fg.items["ph-1"][0] = 'b'
	fg.mu.Unlock()
	if _, e := resumed.UploadStatus(t.Context(), opID); e == nil || e.Code != "content_unverified" {
		t.Fatalf("accepted changed bytes: %v", e)
	}
	fg.mu.Lock()
	fg.items["ph-1"][0] = 'a'
	fg.mu.Unlock()
	reply, e := resumed.UploadStatus(t.Context(), opID)
	if e != nil || reply.State != "committed" || reply.Receipt == nil || reply.Receipt.SHA1 != pin.SHA1 || reply.Receipt.SHA1Source != "content_readback" {
		t.Fatalf("resumed reply: %+v, err=%v", reply, e)
	}
}

func TestVerifyUploadedHeaders(t *testing.T) {
	for _, tc := range []struct {
		length, encoding string
		valid            bool
	}{
		{"3", "identity", true},
		{"", "", true},
		{"4", "", false},
		{"bad", "", false},
		{"3", "br", false},
	} {
		// Keep body bytes correct even for bad headers so only the header check can fail.
		tr := graphHandler(func(w http.ResponseWriter, r *http.Request) {
			body := `{"id":"id","name":"img","size":3,"eTag":"et","cTag":"ct","parentReference":{"id":"album","driveId":"drv"}}`
			h := w.Header()
			if strings.HasSuffix(r.URL.Path, "/content") {
				body = "abc"
				if tc.length != "" {
					h.Set("Content-Length", tc.length)
				}
				if tc.encoding != "" {
					h.Set("Content-Encoding", tc.encoding)
				}
			}
			io.WriteString(w, body)
		})
		c, err := New(Options{Tokens: staticToken("test"), StateDir: t.TempDir(), HTTPClient: &http.Client{Transport: tr}})
		if err != nil {
			t.Fatal(err)
		}
		s := &uploadState{Phase: "verifying", Receipt: &provider.Item{ItemID: "id", CTag: "ct"},
			Pin: provider.UploadPin{DriveID: "drv", TargetParentID: "album", Name: "img", Size: 3, SHA1: fmt.Sprintf("%x", sha1.Sum([]byte("abc")))}}
		e := c.verifyUploaded(t.Context(), s)
		if (e == nil) != tc.valid || (s.Phase == "committed") != tc.valid || e != nil && e.Code != "content_unverified" {
			t.Errorf("headers %+v: phase=%s err=%v", tc, s.Phase, e)
		}
	}
}

func TestOwnPlaceholderRechecksBindings(t *testing.T) {
	for _, tc := range []struct {
		name, albumID, parentID, placeholderParent string
		valid                                      bool
	}{
		{"unchanged", "alb", "albums", "alb", true},
		{"replaced album", "other", "albums", "alb", false},
		{"moved album", "alb", "other", "alb", false},
		{"moved placeholder", "alb", "albums", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1.0/me/drive/items/alb":
					fmt.Fprintf(w, `{"id":%q,"name":"Camera","folder":{},"parentReference":{"id":%q,"driveId":"drv","path":"/drive/root:/MiCloud/gallery/albums"}}`, tc.albumID, tc.parentID)
				case "/v1.0/me/drive/items/alb/children":
					io.WriteString(w, `{"value":[{"id":"ph","name":"img"}]}`)
				case "/v1.0/me/drive/items/ph":
					fmt.Fprintf(w, `{"id":"ph","name":"img","size":0,"eTag":"e","cTag":"c","parentReference":{"id":%q,"driveId":"drv"}}`, tc.placeholderParent)
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}, Options{})
			s := &uploadState{Pin: provider.UploadPin{DriveID: "drv", TargetParentID: "alb", TargetPath: "MiCloud/gallery/albums/Camera", Name: "img"},
				AlbumParentID: "albums", PlaceholderID: "ph", PlaceholderETag: "e", PlaceholderCTag: "c"}
			if e := c.ownPlaceholder(t.Context(), s); (e == nil) != tc.valid {
				t.Fatalf("unexpected binding result: %v", e)
			}
		})
	}
}
