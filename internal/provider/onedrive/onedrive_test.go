package onedrive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

type staticToken string

func (s staticToken) AccessToken(context.Context) (string, error) { return string(s), nil }

const testUploadHost = "upload.my.microsoftpersonalcontent.com"
const testGraphURL = "http://127.0.0.1"

type graphHandler http.HandlerFunc

func (h graphHandler) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w.Result(), nil
}

type fakeGraph struct {
	mu          sync.Mutex
	items       map[string][]byte
	meta        map[string]map[string]any
	offset      int64
	buf         []byte
	seq         int
	sawName     bool
	sessionGETs int
}

func newFakeGraph(t *testing.T) *fakeGraph {
	t.Helper()
	fg := &fakeGraph{
		items: map[string][]byte{},
		meta: map[string]map[string]any{
			"alb1": {
				"id": "alb1", "name": "Camera", "eTag": `"e-alb"`, "cTag": `"c-alb"`,
				"folder":          map[string]any{"childCount": 0},
				"parentReference": map[string]any{"id": "root-albums", "driveId": "drv1", "path": "/drive/root:/MiCloud/gallery/albums"},
			},
		},
	}
	return fg
}

func (fg *fakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == "/v1.0/me/drive":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "drv1", "quota": map[string]any{"total": 1000, "used": 250, "remaining": 750}})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v1.0/me/drive/items/") && strings.Contains(p, ":/") && !strings.HasSuffix(p, "/content"):
		rest := strings.TrimPrefix(p, "/v1.0/me/drive/items/")
		pid, name, _ := strings.Cut(rest, ":/")
		for _, m := range fg.meta {
			pr := m["parentReference"].(map[string]any)
			if pr["id"] == pid && strings.EqualFold(m["name"].(string), name) {
				_ = json.NewEncoder(w).Encode(m)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v1.0/me/drive/items/") && strings.HasSuffix(p, "/children"):
		pid := strings.TrimSuffix(strings.TrimPrefix(p, "/v1.0/me/drive/items/"), "/children")
		vals := []map[string]any{}
		for _, m := range fg.meta {
			pr := m["parentReference"].(map[string]any)
			if pr["id"] == pid {
				vals = append(vals, m)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": vals})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v1.0/me/drive/items/") && strings.HasSuffix(p, "/content"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/v1.0/me/drive/items/"), "/content")
		if r.Header.Get("Authorization") != "" && !strings.HasPrefix(r.URL.RawQuery, "signed=1") {
			w.Header().Set("Location", "https://test.files.1drv.com"+p+"?signed=1")
			w.WriteHeader(http.StatusFound)
			return
		}
		data, ok := fg.items[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case r.Method == http.MethodPost && strings.HasSuffix(p, ":/createUploadSession"):
		var body struct {
			Item map[string]any `json:"item"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, hasName := body.Item["name"]; hasName {
			fg.sawName = true
		}
		fg.seq++
		phID := fmt.Sprintf("ph-%d", fg.seq)
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/v1.0/me/drive/items/alb1:/"), ":/createUploadSession")
		fg.meta[phID] = map[string]any{
			"id": phID, "name": name, "size": 0, "eTag": `"e-ph0"`, "cTag": `"c-ph0"`,
			"file":            map[string]any{"hashes": map[string]any{}},
			"parentReference": map[string]any{"id": "alb1", "driveId": "drv1", "path": "/drive/root:/MiCloud/gallery/albums/Camera"},
		}
		fg.offset = 0
		fg.buf = nil
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uploadUrl":          "https://" + testUploadHost + "/upload/" + phID,
			"expirationDateTime": time.Now().Add(time.Hour).Format(time.RFC3339),
			"nextExpectedRanges": []string{"0-"},
		})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/upload/"):
		fg.sessionGETs++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"expirationDateTime": time.Now().Add(time.Hour).Format(time.RFC3339),
			"nextExpectedRanges": []string{fmt.Sprintf("%d-", fg.offset)},
		})
	case r.Method == http.MethodPut && strings.HasPrefix(p, "/upload/"):
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		phID := strings.TrimPrefix(p, "/upload/")
		chunk, _ := io.ReadAll(r.Body)
		var start, end, total int64
		_, _ = fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total)
		fg.buf = append(fg.buf, chunk...)
		fg.offset = end + 1
		if fg.offset < total {
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"expirationDateTime": time.Now().Add(time.Hour).Format(time.RFC3339),
				"nextExpectedRanges": []string{fmt.Sprintf("%d-%d", fg.offset, total-1)}, // R41 next-end style!
			})
			return
		}
		fg.items[phID] = fg.buf
		sum := sha1.Sum(fg.buf)
		fg.meta[phID]["size"] = total
		fg.meta[phID]["eTag"] = `"e-final"`
		fg.meta[phID]["cTag"] = `"c-final"`
		fg.meta[phID]["file"] = map[string]any{"hashes": map[string]any{"sha1Hash": hex.EncodeToString(sum[:])}}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fg.meta[phID])
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v1.0/me/drive/items/"):
		id := strings.TrimPrefix(p, "/v1.0/me/drive/items/")
		m, ok := fg.meta[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(m)
	case r.Method == http.MethodPut && strings.Contains(p, ":/content"):
		data, _ := io.ReadAll(r.Body)
		sum := sha1.Sum(data)
		id := fmt.Sprintf("put-%d", len(fg.meta)+1)
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/v1.0/me/drive/items/alb1:/"), ":/content")
		fg.items[id] = data
		m := map[string]any{
			"id": id, "name": name, "size": len(data), "eTag": `"e-put"`, "cTag": `"c-put"`,
			"file":            map[string]any{"hashes": map[string]any{"sha1Hash": hex.EncodeToString(sum[:])}},
			"parentReference": map[string]any{"id": "alb1", "driveId": "drv1", "path": "/drive/root:/MiCloud/gallery/albums/Camera"},
		}
		fg.meta[id] = m
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(m)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestOneDriveUploadSessionSafeAndPutSafe(t *testing.T) {
	fg := newFakeGraph(t)
	c, err := New(Options{
		Region: config.RegionConfig{
			Name:         "global",
			GraphBase:    testGraphURL,
			UploadHost:   testUploadHost,
			DownloadHost: "localhost",
		},
		HTTPClient: &http.Client{Transport: graphHandler(fg.serve)},
		Unsigned:   &http.Client{Transport: graphHandler(fg.serve)},
		Tokens:     staticToken("tok"),
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Quota check
	q, qe := c.Quota(ctx)
	if qe != nil || q.Total != 1000 || q.Used != 250 || q.Remaining != 750 {
		t.Fatalf("unexpected quota: %+v err=%v", q, qe)
	}

	// Small PutSafe
	small := []byte("hello-onedrive")
	smSum := sha1.Sum(small)
	it, pe := c.PutSafe(ctx, provider.PutSafeRequest{
		DriveID: "drv1", TargetParentID: "alb1", TargetPath: "MiCloud/gallery/albums/Camera",
		Name: "a.jpg", Size: int64(len(small)), SHA1: hex.EncodeToString(smSum[:]), Data: small,
	})
	if pe != nil || it.Size != int64(len(small)) || it.SHA1 != hex.EncodeToString(smSum[:]) || !c.VerifiedPutSafe() {
		t.Fatalf("PutSafe failed: %+v err=%v verified=%v", it, pe, c.VerifiedPutSafe())
	}

	// Streaming > 8 MiB upload with placeholder, omitted item.name, next-end ACK, and full readback.
	total := int64(9 << 20)
	big := bytes.Repeat([]byte("Z"), int(total))
	bigSum := sha1.Sum(big)
	opID := strings.Repeat("a", 64)
	pin := provider.UploadPin{
		DriveID: "drv1", TargetParentID: "alb1", TargetPath: "MiCloud/gallery/albums/Camera",
		Name: "big.mp4", Size: total, SHA1: hex.EncodeToString(bigSum[:]),
	}
	r1, e1 := c.UploadBegin(ctx, opID, pin)
	if e1 != nil || r1.State != "active" || fg.sawName {
		t.Fatalf("UploadBegin failed: %+v err=%v sawName=%v", r1, e1, fg.sawName)
	}
	r2, e2 := c.UploadChunk(ctx, opID, 0, total, big[:5<<20])
	if e2 != nil || r2.State != "active" || r2.NextExpectedRanges[0] != "5242880-" {
		t.Fatalf("chunk1 failed: %+v err=%v", r2, e2)
	}
	if _, pe := c.UploadChunk(ctx, opID, 0, total, big[:5<<20]); pe == nil || pe.Code != "range_conflict" {
		t.Fatal("accepted a duplicate fragment after 202")
	}
	r3, e3 := c.UploadChunk(ctx, opID, 5<<20, total, big[5<<20:])
	if fg.sessionGETs != 1 {
		t.Fatalf("expected a cold poll only, got %d session GETs", fg.sessionGETs)
	}
	if e3 != nil || r3.State != "committed" || r3.Receipt == nil || r3.Receipt.SHA1Source != "content_readback" || r3.Receipt.SHA1 != pin.SHA1 {
		t.Fatalf("final chunk failed: %+v err=%v", r3, e3)
	}
}
