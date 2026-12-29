package httpapi

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/gallery"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

// The Gallery service owns one writer, rate limiter and ticket table. Replacing
// it on network edits would lose all three. Keep its sealed-file verification
// window stable; only split the verified bytes at the provider boundary.
const galleryWindow = config.DefaultMaxFile / config.ChunkAlignment * config.ChunkAlignment

type uploadChunkKey struct{}

type uploadProfile struct {
	token string
	bytes int64
}

type uploadProfiles struct {
	mu     sync.Mutex
	byItem map[string]uploadProfile
}

// Pin the network profile on admission, before the KSS PUT. The item ID is
// allocated by Gallery and the commit handler verifies the ticket itself.
func (p *protocols) handleGallery(ctx context.Context, method, path string, params state.M, origin string) (state.Response, bool) {
	const full = "/mic/gallery/v3/user/full"
	if method != "POST" || !strings.HasPrefix(path, full) || p.chunkBytes == nil {
		return p.gallery.Handle(ctx, method, path, params, origin)
	}
	if path == full || path == full+"/video" {
		size := p.chunkBytes.Load()
		r, ok := p.gallery.Handle(ctx, method, path, params, origin)
		data := state.Map(r.Body["data"])
		id := state.Text(state.Map(data["kss"])["galleryItemId"])
		if token := state.Text(data["uploadId"]); id != "" && token != "" {
			p.uploads.remember(id, uploadProfile{token, size}, p.gallery.HasUpload)
		}
		return r, ok
	}
	if id, commit := strings.CutSuffix(path, "/storage"); commit {
		id = strings.TrimPrefix(strings.TrimPrefix(id, full+"/"), "video/")
		if size := p.uploads.size(id); size > 0 {
			ctx = context.WithValue(ctx, uploadChunkKey{}, size)
		}
	}
	return p.gallery.Handle(ctx, method, path, params, origin)
}

func (u *uploadProfiles) remember(id string, profile uploadProfile, live func(string) bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	// Gallery expires abandoned tickets independently; bound this index by
	// its live reservations rather than retaining one entry per upload.
	if u.byItem == nil {
		u.byItem = make(map[string]uploadProfile)
	}
	for item, old := range u.byItem {
		if !live(old.token) {
			delete(u.byItem, item)
		}
	}
	u.byItem[id] = profile
}

func (u *uploadProfiles) size(id string) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.byItem[id].bytes
}

type galleryProvider struct {
	provider.StorageProvider
	dir          string
	reader       gallery.AlbumReader
	defaultChunk int64
}

// Gallery checks the lease and binding before each journal window. If that
// window needs multiple wire requests, don't continue after local revocation
// or a change of binding between requests.
func (c galleryProvider) windowGuard() func() bool {
	intent := ledger.NewSteadyIntent(c.dir)
	pins := filepath.Join(c.dir, "gallery-albums.json")
	read := func() (gallery.RootPin, string, []byte, []gallery.NativeAlbum, bool) {
		root, rootErr := gallery.ReadSteadyRoot(c.dir)
		key, intentErr := intent.Read()
		raw, pinErr := config.ReadPrivateFile(pins, 8<<20)
		rows, albumErr := c.reader.ReadAlbums()
		_, marker := os.Lstat(filepath.Join(c.dir, "gallery-steady.disabled"))
		ok := rootErr == nil && intentErr == nil && key != "" && pinErr == nil && albumErr == nil && os.IsNotExist(marker)
		return root, key, raw, rows, ok
	}
	root, key, raw, rows, ok := read()
	if !ok {
		return nil
	}
	rows = slices.Clone(rows)
	return func() bool {
		r, k, b, a, ok := read()
		return ok && r == root && k == key && bytes.Equal(b, raw) && slices.Equal(a, rows)
	}
}

func (c galleryProvider) UploadChunk(ctx context.Context, op string, start, total int64, data []byte) (provider.UploadSessionReply, *provider.Error) {
	size, _ := ctx.Value(uploadChunkKey{}).(int64)
	if size <= 0 {
		size = c.defaultChunk
	}
	if size <= 0 || size > config.MaxChunkBytes || size%config.ChunkAlignment != 0 {
		return provider.UploadSessionReply{}, &provider.Error{Status: 400, Stage: "session", Code: "invalid_chunk"}
	}
	if int64(len(data)) <= size {
		return c.StorageProvider.UploadChunk(ctx, op, start, total, data)
	}
	guard := c.windowGuard()
	if guard == nil {
		return provider.UploadSessionReply{}, &provider.Error{Status: 409, Stage: "session", Code: "binding_unavailable"}
	}
	// No copies, speculative acknowledgements or retries. A shorter aligned
	// tail can occur at the end of each durable Gallery journal window.
	for int64(len(data)) > size {
		reply, err := c.StorageProvider.UploadChunk(ctx, op, start, total, data[:size:size])
		if err != nil {
			return provider.UploadSessionReply{}, err
		}
		start += size
		if !reply.OK || !reply.Settled || reply.OperationID != op || reply.State != "active" || reply.Receipt != nil ||
			len(reply.NextExpectedRanges) != 1 || reply.NextExpectedRanges[0] != strconv.FormatInt(start, 10)+"-" {
			return provider.UploadSessionReply{}, &provider.Error{Status: 409, Stage: "session", Code: "range_conflict"}
		}
		if ctx.Err() != nil || !guard() {
			return provider.UploadSessionReply{}, &provider.Error{Status: 409, Stage: "session", Code: "binding_changed"}
		}
		data = data[size:]
	}
	return c.StorageProvider.UploadChunk(ctx, op, start, total, data)
}
