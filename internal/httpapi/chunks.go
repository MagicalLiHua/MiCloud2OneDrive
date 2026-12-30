package httpapi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"

	"github.com/huali/m2od/internal/config"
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

func (c galleryProvider) SupportsDeltaFolder() bool {
	if cap, ok := c.StorageProvider.(interface{ SupportsDeltaFolder() bool }); ok {
		return cap.SupportsDeltaFolder()
	}
	_, ok := c.StorageProvider.(provider.DeltaFolderLister)
	return ok
}

// Gallery journals and guards each wire request before calling UploadChunk.
func (c galleryProvider) DeltaFolder(ctx context.Context, req provider.FolderRequest, deltaLink string, limit int) (provider.DeltaResult, *provider.Error) {
	dl, ok := c.StorageProvider.(provider.DeltaFolderLister)
	if !ok {
		return provider.DeltaResult{}, &provider.Error{Status: 501, Stage: "delta", Code: "unsupported"}
	}
	return dl.DeltaFolder(ctx, req, deltaLink, limit)
}

func (c galleryProvider) VerifiedPutSafe() bool {
	vp, ok := c.StorageProvider.(interface{ VerifiedPutSafe() bool })
	return ok && vp.VerifiedPutSafe()
}

func (c galleryProvider) UploadChunkSize(ctx context.Context) int64 {
	if size, ok := ctx.Value(uploadChunkKey{}).(int64); ok {
		return size
	}
	return c.defaultChunk
}

// UploadStatus has just polled OneDrive and persisted the settled offset.
// Read only the binding fields of its private operation record. Never infer
// ownership from the filename, zero length or an active range alone.
func (c galleryProvider) OwnUploadPlaceholder(ctx context.Context, op string, pin provider.UploadPin, root string, offset int64, item provider.Item) bool {
	if !c.VerifiedUploadReadback() || !journalID.MatchString(op) || !item.OK || item.IsFolder || item.Size != 0 ||
		item.DriveID != pin.DriveID || item.ParentID != pin.TargetParentID || item.Name != pin.Name {
		return false
	}
	raw, err := config.ReadPrivateFile(filepath.Join(c.dir, "gallery-upload-"+op+".state"), 64<<10)
	var state struct {
		OperationID, Phase, AlbumParentID               string
		Pin                                             provider.UploadPin
		Offset                                          int64
		PlaceholderID, PlaceholderETag, PlaceholderCTag string
	}
	if err != nil || json.Unmarshal(raw, &state) != nil || state.OperationID != op || state.Phase != "active" ||
		state.Pin != pin || state.AlbumParentID != root || state.Offset != offset || state.PlaceholderID == "" ||
		state.PlaceholderID != item.ItemID || state.PlaceholderETag != item.ETag || state.PlaceholderCTag != item.CTag {
		return false
	}
	st, e := c.StatByID(ctx, item.ItemID)
	return e == nil && st.OK && !st.IsFolder && st.Size == 0 && st.ItemID == item.ItemID &&
		st.DriveID == pin.DriveID && st.ParentID == pin.TargetParentID && st.Name == pin.Name &&
		(st.Path == "" || st.Path == pin.TargetPath+"/"+pin.Name) && st.ETag == item.ETag && st.CTag == item.CTag
}
