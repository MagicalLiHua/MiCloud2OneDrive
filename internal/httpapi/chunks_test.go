package httpapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/micloudsync/state"
	"github.com/huali/m2od/internal/provider"
)

type chunkProbe struct {
	provider.StorageProvider
	chunks []int
}

func (*chunkProbe) ResolveFolder(context.Context, provider.FolderRequest) (provider.Item, *provider.Error) {
	return provider.Item{OK: true, IsFolder: true, DriveID: "drive", FolderID: "camera", ItemID: "camera",
		ParentID: "root", Path: "MiCloud/gallery/albums/Camera", Name: "Camera", ETag: "folder"}, nil
}

func (*chunkProbe) ListPage(_ context.Context, opts provider.ListOptions) (provider.ListResult, *provider.Error) {
	return provider.ListResult{OK: true, Complete: true, Folder: opts.FolderPath, FolderID: "camera",
		DriveID: "drive", UpdatedAt: time.Now().UnixMilli()}, nil
}

func (*chunkProbe) UploadBegin(_ context.Context, op string, _ provider.UploadPin) (provider.UploadSessionReply, *provider.Error) {
	return provider.UploadSessionReply{OK: true, Settled: true, OperationID: op, State: "active", NextExpectedRanges: []string{"0-"}}, nil
}

func (p *chunkProbe) UploadChunk(_ context.Context, op string, start, total int64, data []byte) (provider.UploadSessionReply, *provider.Error) {
	p.chunks = append(p.chunks, len(data))
	// Deliberately return a wrong acknowledgement on the second call.
	end := start + int64(len(data))
	if len(p.chunks) == 2 {
		end++
	}
	return provider.UploadSessionReply{OK: true, Settled: true, OperationID: op, State: "active", NextExpectedRanges: []string{fmt.Sprint(end) + "-"}}, nil
}

func TestChunkReloadPinsGalleryTicket(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("reloadBeforeAdmission=%v", before), func(t *testing.T) {
			f := setup(t, false)
			const next = 1280 << 10
			const initial = 2560 << 10
			reload := func(n int) { f.post("/local/admin/netdial", state.M{"chunkBytes": n}, 200) }
			reload(initial)
			p := f.api.protocols
			remote := &chunkProbe{}
			store := newCloudStore(f.api.rt)
			store.StorageProvider = remote
			cfg := f.api.rt.config()
			cfg.Gallery.Mode, cfg.Gallery.MaxFileBytes = "steady", 16<<20
			for name, doc := range map[string]string{
				"gallery-steady-root.json": `{"driveId":"drive","folderId":"root"}`,
				"gallery-albums.json":      `{"version":1,"albums":{"11":{"driveId":"drive","folderId":"camera","displayName":"Camera"}},"published":{}}` + "\n",
			} {
				if err := config.WritePrivateFile(filepath.Join(f.dir, name), []byte(doc)); err != nil {
					t.Fatal(err)
				}
			}
			album := state.M{"id": "11", "fileName": "Camera", "status": "custom", "description": state.M{"localFile": "DCIM/Camera"}}
			plan, err := ledger.EncodeBase(state.M{"tagCounter": 1, "idCounter": 11, "items": state.M{}, "thumbnails": state.M{}, "albums": state.M{"11": album}}, "", 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			g, err := newGallery(cfg, store, galleryReplayStore{plan: plan}, nil, nativeCamera{})
			if err != nil {
				t.Fatal(err)
			}
			f.api.mu.Lock()
			_ = p.gallery.Shutdown()
			p.gallery = g
			f.api.mu.Unlock()
			want := initial
			if before {
				reload(next)
				want = next
			}
			data := make([]byte, 9<<20)
			const path = "/mic/gallery/v3/user/full/video"
			r := f.post(path, state.M{"content": state.M{"fileName": "clip.mp4", "groupId": "11", "size": len(data), "sha1": fmt.Sprintf("%x", sha1.Sum(data))}}, 200)
			token, id := state.Text(r["uploadId"]), state.Text(state.Map(r["content"])["id"])
			if !before {
				reload(next)
			}
			f.post("/mic/gallery/v3/flush", state.M{}, 200)
			receipt := f.json(f.request("PUT", "/kss/upload/"+token, bytes.NewReader(data)), 200)
			f.post(path+"/"+id+"/storage", state.M{"upload_id": token, "commit_meta": receipt["commitMeta"]}, 503)
			if !slices.Equal(remote.chunks, []int{want, want}) {
				t.Fatalf("chunk sizes: %v; expected two %d byte chunks followed by a hold", remote.chunks, want)
			}
		})
	}
}
