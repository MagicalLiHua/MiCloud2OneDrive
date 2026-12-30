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

func TestPendingChunkRecoversOnlyExactCheckpoints(t *testing.T) {
	fg := newFakeGraph(t)
	ctx := t.Context()
	op := strings.Repeat("d", 64)
	const start = 5 << 20
	const end = start + 2*chunkAlignment
	data := bytes.Repeat([]byte("x"), 9<<20)
	data[start], data[end] = 'y', 'z'
	pin := provider.UploadPin{DriveID: "drv1", TargetParentID: "alb1", TargetPath: "MiCloud/gallery/albums/Camera",
		Name: "big.mp4", Size: int64(len(data)), SHA1: fmt.Sprintf("%x", sha1.Sum(data))}
	dir := t.TempDir()
	transport := graphHandler(fg.serve)
	restart := func(unsigned http.RoundTripper) *Client {
		t.Helper()
		c, err := New(Options{Region: config.RegionConfig{GraphBase: testGraphURL, UploadHost: testUploadHost},
			Tokens: staticToken("test"), StateDir: dir, HTTPClient: &http.Client{Transport: transport},
			Unsigned: &http.Client{Transport: unsigned}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := restart(transport)
	if _, e := c.UploadBegin(ctx, op, pin); e != nil {
		t.Fatal(e)
	}
	if _, e := c.UploadChunk(ctx, op, 0, pin.Size, data[:start]); e != nil {
		t.Fatal(e)
	}
	// Stop at the transport boundary, after persisting pending intent.
	crash := func(from, to int64, sent bool) {
		t.Helper()
		c = restart(testTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPut {
				return transport.RoundTrip(r)
			}
			if sent {
				resp, err := transport.RoundTrip(r)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
			} else {
				r.Body.Close()
			}
			return nil, io.ErrUnexpectedEOF
		}))
		if _, e := c.UploadChunk(ctx, op, from, pin.Size, data[from:to]); e == nil || e.Code != "session_failed" {
			t.Fatalf("expected interrupted PUT: %v", e)
		}
		c = restart(transport)
	}
	check := func(want int64) {
		t.Helper()
		reply, e := c.UploadStatus(ctx, op)
		if e != nil || reply.State != "active" || len(reply.NextExpectedRanges) != 1 || reply.NextExpectedRanges[0] != fmt.Sprintf("%d-", want) {
			t.Fatalf("want offset %d, got %+v, err=%v", want, reply, e)
		}
	}
	crash(start, end, false)
	fg.offset = start + chunkAlignment
	if _, e := c.UploadStatus(ctx, op); e == nil || e.Code != "unsettled_range" {
		t.Fatalf("accepted intermediate boundary: %v", e)
	}
	fg.offset = start
	check(start)
	crash(start, end, true) // same PUT accepted, but the 202 was lost
	check(end)
	crash(end, pin.Size, false)
	check(end)
	reply, e := c.UploadChunk(ctx, op, end, pin.Size, data[end:])
	if e != nil || reply.State != "committed" || reply.Receipt == nil || reply.Receipt.SHA1 != pin.SHA1 {
		t.Fatalf("wrong resumed digest: %+v, err=%v", reply, e)
	}
}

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
	// Once committed with a verified content_readback digest, subsequent
	// UploadStatus polls must verify metadata via StatByID without re-downloading.
	fg.mu.Lock()
	fg.items["ph-1"][0] ^= 0xff
	fg.mu.Unlock()
	reply2, e2 := resumed.UploadStatus(t.Context(), opID)
	if e2 != nil || reply2.State != "committed" || reply2.Receipt == nil || reply2.Receipt.SHA1 != pin.SHA1 || reply2.Receipt.SHA1Source != "content_readback" {
		t.Fatalf("repeat committed status should reuse verified receipt: %+v, err=%v", reply2, e2)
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
				case "/v1.0/me/drive/items/alb:/img":
					fmt.Fprintf(w, `{"id":"ph","name":"img","size":0,"eTag":"e","cTag":"c","parentReference":{"id":%q,"driveId":"drv"}}`, tc.placeholderParent)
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
