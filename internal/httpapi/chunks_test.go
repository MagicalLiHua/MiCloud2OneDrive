package httpapi

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/ledger"
	"github.com/huali/m2od/internal/protocol/gallery"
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

type resumeProbe struct {
	provider.StorageProvider
	data   []byte
	row    provider.Item
	starts []int64
	begins int
	offset int64
	lost   bool
}

func (p *resumeProbe) UploadBegin(ctx context.Context, op string, _ provider.UploadPin) (provider.UploadSessionReply, *provider.Error) {
	p.begins++
	return p.UploadStatus(ctx, op)
}

func (p *resumeProbe) UploadStatus(_ context.Context, op string) (provider.UploadSessionReply, *provider.Error) {
	r := provider.UploadSessionReply{OK: true, Settled: true, OperationID: op, State: "active", NextExpectedRanges: []string{fmt.Sprint(p.offset) + "-"}}
	if p.offset == p.row.Size {
		r.State, r.Receipt, r.NextExpectedRanges = "committed", &p.row, nil
	}
	return r, nil
}

func (p *resumeProbe) UploadChunk(ctx context.Context, op string, start, total int64, data []byte) (provider.UploadSessionReply, *provider.Error) {
	p.starts = append(p.starts, start)
	p.offset = start + int64(len(data))
	if p.lost || total != p.row.Size || !bytes.Equal(data, p.data[start:p.offset]) {
		return provider.UploadSessionReply{}, &provider.Error{Status: 409}
	}
	return p.UploadStatus(ctx, op)
}

func (p *resumeProbe) StatByID(context.Context, string) (provider.Item, *provider.Error) {
	return p.row, nil
}
func (p *resumeProbe) OpenContent(context.Context, string, string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	return io.NopCloser(bytes.NewReader(p.data)), 200, nil, nil
}

func TestGalleryWireResumeInsideWindow(t *testing.T) {
	// The production 10 MiB buffer divides evenly by the 5 MiB wire profile.
	const wire = 5 << 20
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lostReply=%v", lost), func(t *testing.T) {
			data := make([]byte, 11<<20)
			data[wire], data[galleryWindow] = 1, 2
			pin := provider.UploadPin{DriveID: "drive", TargetParentID: "camera", TargetPath: "MiCloud/gallery/albums/Camera", Name: "clip.mp4", Size: int64(len(data)), SHA1: fmt.Sprintf("%x", sha1.Sum(data))}
			remote := &resumeProbe{data: data, lost: lost, row: provider.Item{
				OK: true, ItemID: "video", DriveID: pin.DriveID, ParentID: pin.TargetParentID,
				Path: pin.TargetPath + "/" + pin.Name, Name: pin.Name, Size: pin.Size, SHA1: pin.SHA1, ETag: "e", CTag: "c",
			}}
			dir := t.TempDir()
			interrupted := true
			profile := int64(wire)
			publish := func() error {
				p := galleryProvider{StorageProvider: remote, dir: dir, defaultChunk: profile}
				_, err := gallery.StreamPublish(t.Context(), p, pin, bytes.NewReader(data), galleryDisk(dir), galleryWindow, func(string) error {
					if interrupted && remote.offset == wire {
						return io.ErrUnexpectedEOF // ACK received, next request blocked
					}
					return nil
				})
				return err
			}
			if publish() == nil || remote.offset != wire || !slices.Equal(remote.starts, []int64{0}) {
				t.Fatal("expected interruption at 5 MiB", remote.starts, remote.offset)
			}
			interrupted, remote.lost = false, false
			profile = config.MaxChunkBytes // reloaded profile must not change the recorded boundary
			remote.offset = wire + config.ChunkAlignment
			if publish() == nil || len(remote.starts) != 1 {
				t.Fatal("accepted speculative aligned offset")
			}
			remote.offset = wire
			if err := publish(); err != nil || remote.begins != 1 || !slices.Equal(remote.starts, []int64{0, wire, galleryWindow}) {
				t.Fatal("incorrect wire resume", err, remote.begins, remote.starts)
			}
		})
	}
}

func TestOneDrivePlaceholderOperationBinding(t *testing.T) {
	const folder = "MiCloud/gallery/albums/Camera"
	store := blobTestStore(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/items/ph") {
			t.Fatal(req.Method, req.URL.Path)
		}
		w := httptest.NewRecorder()
		fmt.Fprintf(w, `{"id":"ph","name":"clip.mp4","size":0,"eTag":"e","cTag":"c","parentReference":{"id":"camera","driveId":"drive","path":"/drive/root:/%s"}}`, folder)
		return w.Result(), nil
	})
	dir, op := t.TempDir(), strings.Repeat("a", 64)
	p := galleryProvider{StorageProvider: store, dir: dir}
	pin := provider.UploadPin{DriveID: "drive", TargetParentID: "camera", TargetPath: folder, Name: "clip.mp4", Size: 9 << 20, SHA1: strings.Repeat("a", 40)}
	item := provider.Item{OK: true, ItemID: "ph", DriveID: "drive", ParentID: "camera", Name: pin.Name, ETag: "e", CTag: "c", Path: folder + "/" + pin.Name}
	doc := state.M{"operationId": op, "phase": "active", "pin": pin, "offset": 5 << 20, "albumParentId": "root", "placeholderId": "ph", "placeholderETag": "e", "placeholderCTag": "c"}
	check := func(key string, want bool) {
		t.Helper()
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := config.WritePrivateFile(filepath.Join(dir, "gallery-upload-"+op+".state"), raw); err != nil {
			t.Fatal(err)
		}
		if p.OwnUploadPlaceholder(t.Context(), op, pin, "root", 5<<20, item) != want {
			t.Fatal(key)
		}
	}
	check("exact binding", true)
	mismatches := state.M{
		"operationId": "other", "pin": provider.UploadPin{}, "offset": 0, "phase": "pending",
		"albumParentId": "wrong", "placeholderId": "other", "placeholderETag": "new", "placeholderCTag": "new",
	}
	for key, wrong := range mismatches {
		prev := doc[key]
		doc[key] = wrong
		check(key, false)
		doc[key] = prev
	}
}
