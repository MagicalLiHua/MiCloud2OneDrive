package httpapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type streamRemote struct {
	provider.StorageProvider
	name, tag string
	data      []byte
	headers   map[string]string
	opens     int
}

func (p *streamRemote) Name() string { return p.name }
func (p *streamRemote) StatByID(_ context.Context, id string) (provider.Item, *provider.Error) {
	return provider.Item{ItemID: id, DriveID: "drive", ETag: p.tag, Size: 10}, nil
}
func (p *streamRemote) OpenContent(_ context.Context, _, _ string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	p.opens++
	return io.NopCloser(bytes.NewReader(p.data)), 200, p.headers, nil
}

func streamFixture(t *testing.T) (*streamRemote, func(bool, string) *httptest.ResponseRecorder) {
	t.Helper()
	f := setup(t, false)
	p := &streamRemote{name: "onedrive", tag: `"v1"`, data: []byte("0123456789"), headers: map[string]string{}}
	row := state.M{"id": "11", "tag": 1, "status": "custom", "size": 10, "type": "video", "mimeType": "video/mp4", "fileName": "private.mov", "_cloudpierItemId": "cloud-private-11", "sha1": fmt.Sprintf("%x", sha1.Sum(p.data))}
	plan, err := ledger.EncodeBase(state.M{"tagCounter": 1, "idCounter": 11, "items": state.M{"11": row}, "thumbnails": state.M{}, "albums": state.M{}}, "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	g, err := newGallery(f.api.rt.config(), p, galleryReplayStore{plan: plan}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.api.protocols.gallery.Shutdown()
	f.api.protocols.gallery = g
	f.api.rt.provider = p
	return p, func(thumb bool, span string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/cloudpier-content/11?q=query-value", nil)
		if span != "" {
			req.Header.Set("Range", span)
		}
		w := httptest.NewRecorder()
		f.api.galleryContent(w, req, "11", thumb)
		log := f.logs.String()
		if !strings.Contains(log, fmt.Sprintf("status=%d route=gallery thumb=%t reuse=false mode=", w.Code, thumb)) || !strings.Contains(log, " length=") {
			t.Error("missing stream diagnostic")
		}
		return w
	}
}

func TestStreamOriginalIntegrityAndCache(t *testing.T) {
	p, get := streamFixture(t)
	p.headers["Content-Encoding"] = "gzip"
	if w := get(false, ""); w.Code != 502 {
		t.Fatalf("encoded stream: %d", w.Code)
	}
	delete(p.headers, "Content-Encoding")
	p.data = []byte("01234567890")
	if w := get(false, ""); w.Code != 502 {
		t.Fatalf("chunked trailing data: %d", w.Code)
	}
	p.data = []byte("012345678X")
	p.headers["Content-Length"] = "10"
	if w := get(false, ""); w.Code != 502 {
		t.Fatalf("bad SHA1: %d", w.Code)
	}
	p.data = []byte("0123456789")
	for range 2 {
		if w := get(false, ""); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), p.data) {
			t.Fatalf("original: %d", w.Code)
		}
	}
	if p.opens != 4 {
		t.Fatalf("wrong original cache behavior: %d", p.opens)
	}
	if w := get(false, "bytes=3-5"); w.Code != 206 || w.Body.String() != "345" {
		t.Fatal("ignored range not sliced")
	}
}

func TestNativeThumbnailOnlyAndScopedCache(t *testing.T) {
	p, get := streamFixture(t)
	p.name = "webdav"
	if w := get(true, ""); w.Code != 404 || p.opens != 0 {
		t.Fatal("WebDAV thumbnail fetched original")
	}
	p.name = "onedrive"
	p.headers["Content-Type"] = "image/jpeg"
	if w := get(true, ""); w.Code != 502 {
		t.Fatal("served mislabeled original video as thumbnail")
	}
	p.opens = 0
	p.data = []byte("not an image")
	get(true, "")
	get(true, "")
	if p.opens != 2 {
		t.Fatal("cached non-image thumbnail")
	}
	var img bytes.Buffer
	if err := jpeg.Encode(&img, image.NewGray(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	p.data = append(img.Bytes(), make([]byte, maxThumbnailBytes+1-img.Len())...)
	if w := get(true, ""); w.Code != 502 {
		t.Fatalf("oversize thumbnail: %d", w.Code)
	}
	p.data = img.Bytes()
	for range 2 {
		if w := get(true, ""); w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(w.Body.Bytes(), p.data) {
			t.Fatalf("thumbnail: %d", w.Code)
		}
	}
	if p.opens != 4 {
		t.Fatalf("JPEG not cached: %d", p.opens)
	}
	p.tag = `"v2"`
	get(true, "")
	if p.opens != 5 {
		t.Fatal("stale thumbnail across item versions")
	}
	if w := get(true, "bytes=1-2"); w.Code != 206 || !bytes.Equal(w.Body.Bytes(), p.data[1:3]) {
		t.Fatal("thumbnail slicing")
	}
}

func TestExactMediaReader(t *testing.T) {
	for _, data := range []string{"abc", "ab", "abcd"} {
		r := &exactMediaReader{src: strings.NewReader(data), left: 3}
		var b bytes.Buffer
		_, err := io.CopyN(&b, r, 3)
		if (err == nil) != (data == "abc") {
			t.Fatalf("unexpected length result %d: %v", len(data), err)
		}
	}
}
