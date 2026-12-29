package gallery

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

type streamProbe struct {
	provider.StorageProvider
	t                              *testing.T
	store                          FileStore
	pin                            provider.UploadPin
	row                            provider.Item
	data                           []byte
	offset                         int64
	op                             string
	chunks                         []int
	begins, stats, reads, statuses int
	fault                          string
}

func newStreamProbe(t *testing.T) *streamProbe {
	data := make([]byte, 9<<20)
	for i := 0; i < len(data); i += 4096 {
		data[i] = byte(i / 4096)
	}
	sha := sha1.Sum(data)
	p := provider.UploadPin{DriveID: "drive", TargetParentID: "parent", TargetPath: "MiCloud/gallery/albums/Camera",
		Name: "movie.mp4", Size: int64(len(data)), SHA1: hex.EncodeToString(sha[:])}
	return &streamProbe{t: t, store: FileStore{Dir: t.TempDir()}, pin: p, data: data,
		row: provider.Item{OK: true, ItemID: "item1", DriveID: p.DriveID, ParentID: p.TargetParentID,
			Name: p.Name, Size: p.Size, SHA1: p.SHA1, Path: p.TargetPath + "/" + p.Name, ETag: "e", CTag: "c"}}
}

func (f *streamProbe) checkIntent(phase string, off int64) {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.store.Dir, "stream-journals", f.op+".journal"))
	if err != nil {
		f.t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(b, []byte{'\n'}), []byte{'\n'})
	var last streamRecord
	if json.Unmarshal(lines[len(lines)-1], &last) != nil || last.Phase != phase || last.Start != off ||
		last.Checksum != streamSeal(last.streamBody) || last.Seq != int64(len(lines)) || last.OperationID != f.op {
		f.t.Fatalf("expected durable %s at %d before call, got %s", phase, off, b)
	}
}

func (f *streamProbe) reply() provider.UploadSessionReply {
	r := provider.UploadSessionReply{OK: true, OperationID: f.op, Settled: true, State: "active"}
	if f.offset == f.pin.Size {
		r.State = "committed"
		r.Receipt = &f.row
	} else {
		r.NextExpectedRanges = []string{strconv.FormatInt(f.offset, 10) + "-"}
	}
	return r
}
func (f *streamProbe) UploadBegin(_ context.Context, id string, pin provider.UploadPin) (provider.UploadSessionReply, *provider.Error) {
	f.begins++
	if f.begins != 1 || pin != f.pin || !streamDigest(id) {
		f.t.Fatal("repeated or unpinned begin")
	}
	f.op = id
	f.checkIntent("create", 0)
	r := f.reply()
	switch f.fault {
	case "ambiguous":
		r.NextExpectedRanges = []string{"0-", "512-"}
	case "unsettled":
		r.Settled = false
	case "wrong_operation":
		r.OperationID = "wrong"
	case "changed_stage":
		f.data[1] ^= 1
	}
	return r, nil
}
func (f *streamProbe) UploadChunk(_ context.Context, id string, off, total int64, b []byte) (provider.UploadSessionReply, *provider.Error) {
	if off != f.offset || id != f.op || total != f.pin.Size || !bytes.Equal(b, f.data[off:off+int64(len(b))]) {
		f.t.Fatal("chunk mismatch")
	}
	f.chunks = append(f.chunks, len(b))
	f.offset += int64(len(b))
	if f.offset == total {
		f.checkIntent("finalize", off)
		if f.fault == "lost_final" {
			return provider.UploadSessionReply{}, &provider.Error{Status: 503}
		}
	} else {
		f.checkIntent("chunk", off)
		if f.fault == "lost_chunk" {
			return provider.UploadSessionReply{}, &provider.Error{Status: 503}
		}
		if f.fault == "switch" {
			if err := os.Symlink("missing", filepath.Join(f.store.Dir, "gallery-steady.disabled")); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	return f.reply(), nil
}
func (f *streamProbe) UploadStatus(_ context.Context, id string) (provider.UploadSessionReply, *provider.Error) {
	if id != f.op {
		f.t.Fatal("reconciled wrong operation")
	}
	f.statuses++
	if f.fault == "lost_chunk" {
		return provider.UploadSessionReply{}, &provider.Error{Status: 503}
	}
	return f.reply(), nil
}
func (f *streamProbe) StatByID(_ context.Context, id string) (provider.Item, *provider.Error) {
	f.stats++
	if id != f.row.ItemID || f.offset != f.pin.Size {
		f.t.Fatal("stat before commit")
	}
	row := f.row
	row.SHA1 = "" // QuickXor-only account
	if f.stats == 2 {
		row.ETag = "updated"
		if f.fault == "changed_version" {
			row.CTag = "changed"
		}
	}
	return row, nil
}
func (f *streamProbe) OpenContent(_ context.Context, id, header string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	if f.stats != 1 || id != f.row.ItemID || header != "" {
		f.t.Fatal("readback must be full and between stats")
	}
	f.reads++
	status := 200
	data := f.data
	switch f.fault {
	case "corrupt":
		data[0] ^= 1
	case "partial":
		status = 206
	case "short":
		data = data[:len(data)-1]
	}
	return io.NopCloser(bytes.NewReader(data)), status, nil, nil
}

func TestStreamPublishNineMiB(t *testing.T) {
	f := newStreamProbe(t)
	stage, err := f.store.NewStage(bytes.NewReader(f.data), f.pin.Size)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Cleanup()
	var phases []string
	guard := func(phase string) error {
		phases = append(phases, phase)
		return nil
	}
	got, err := StreamPublish(t.Context(), f, f.pin, stage.Reader(), f.store, 0, guard)
	if err != nil {
		t.Fatal(err)
	}
	if got.ItemID != "item1" || got.CTag != "c" || got.ETag != "updated" || got.SHA1 != f.pin.SHA1 || got.SHA1Source != "content" ||
		f.begins != 1 || f.stats != 2 || f.reads != 1 || !reflect.DeepEqual(f.chunks, []int{5 << 20, 4 << 20}) ||
		!reflect.DeepEqual(phases, []string{"create", "chunk", "finalize", "verified"}) {
		t.Fatalf("unexpected publication: %+v chunks=%v guards=%v", got, f.chunks, phases)
	}
	if err := stage.Cleanup(); err != nil {
		t.Fatal(err)
	}
	streamEmpty(t, f.store, "staging")
	streamEmpty(t, f.store, "stream-journals")
}

func (f *streamProbe) publish() error {
	policy, err := NewSteadyPolicy(config.GalleryConfig{Mode: "steady"}, f.store.Dir, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = StreamPublish(f.t.Context(), f, f.pin, bytes.NewReader(f.data), f.store, config.DefaultChunkBytes,
		func(string) error { return policy.Active() })
	return err
}

func TestStreamReconcileNeverRepeatsMutation(t *testing.T) {
	f := newStreamProbe(t)
	f.fault = "lost_chunk"
	if f.publish() == nil || len(f.chunks) != 1 || f.statuses != 1 {
		t.Fatal("did not hold ambiguous chunk")
	}
	f.fault = "lost_final"
	if err := f.publish(); err != nil {
		t.Fatal(err)
	}
	if f.begins != 1 || len(f.chunks) != 2 || f.statuses != 3 || f.reads != 1 {
		t.Fatal("repeated provider mutation")
	}
	streamEmpty(t, f.store, "stream-journals")
}

type pendingDAVProbe struct {
	*streamProbe
	wire int64
}

func (f pendingDAVProbe) UploadChunkSize(context.Context) int64 { return f.wire }

func (f pendingDAVProbe) UploadChunk(ctx context.Context, id string, off, total int64, b []byte) (provider.UploadSessionReply, *provider.Error) {
	if off == 0 {
		return f.streamProbe.UploadChunk(ctx, id, off, total, b)
	}
	f.checkIntent("finalize", off)
	if off != f.offset || !bytes.Equal(b, f.data[off:]) {
		f.t.Fatal("changed pending WebDAV final range")
	}
	f.chunks = append(f.chunks, len(b))
	return provider.UploadSessionReply{}, &provider.Error{Status: 409}
}

func TestStreamWebDAVPendingFinalSurvivesSmallerProfile(t *testing.T) {
	f := newStreamProbe(t)
	f.pin.DriveID, f.row.DriveID = "webdav", "webdav"
	publish := func(wire int64) error {
		_, err := StreamPublish(t.Context(), pendingDAVProbe{f, wire}, f.pin, bytes.NewReader(f.data),
			f.store, config.DefaultChunkBytes, func(string) error { return nil })
		return err
	}
	for _, wire := range []int64{config.DefaultChunkBytes, config.ChunkAlignment} {
		if err := publish(wire); err != errStreamSession {
			t.Fatalf("expected pending PUT, got %v", err)
		}
		f.checkIntent("finalize", 5<<20)
	}
	f.offset = f.pin.Size // the original PUT became visible after the retry
	if err := publish(config.ChunkAlignment); err != nil {
		t.Fatal(err)
	}
	if f.begins != 1 || f.reads != 1 || !reflect.DeepEqual(f.chunks, []int{5 << 20, 4 << 20, 4 << 20}) {
		t.Fatalf("unexpected recovery: begins=%d reads=%d chunks=%v", f.begins, f.reads, f.chunks)
	}
	streamEmpty(t, f.store, "stream-journals")
}

func TestStreamSwitchRecheckedBeforeFinalize(t *testing.T) {
	f := newStreamProbe(t)
	f.fault = "switch"
	if f.publish() != errStreamGuard || len(f.chunks) != 1 || f.reads != 0 {
		t.Fatal("published after kill switch")
	}
}

func TestStreamSourceAndReceiptFailClosed(t *testing.T) {
	for _, fault := range []string{"ambiguous", "unsettled", "wrong_operation", "changed_stage", "changed_version", "partial", "short", "corrupt"} {
		t.Run(fault, func(t *testing.T) {
			f := newStreamProbe(t)
			f.fault = fault
			if f.publish() == nil {
				t.Fatal("accepted bad upload")
			}
			switch fault {
			case "ambiguous", "unsettled", "wrong_operation", "changed_stage":
				if f.begins != 1 || len(f.chunks) != 0 {
					t.Fatal("sent chunk despite ambiguous session or changed source")
				}
			default:
				if f.reads != 1 {
					t.Fatal("failure did not exercise readback")
				}
				logs, err := os.ReadDir(filepath.Join(f.store.Dir, "stream-journals"))
				if err != nil || len(logs) != 1 {
					t.Fatal("unverified upload lost recovery journal")
				}
			}
		})
	}
}

func TestStreamRejectBeforeMutation(t *testing.T) {
	f := newStreamProbe(t)
	f.pin.SHA1 = strings.Repeat("b", 40)
	if f.publish() != errStage || f.begins != 0 {
		t.Fatal("mismatched digest accepted")
	}
	f.pin.SHA1 = f.row.SHA1
	_, err := StreamPublish(t.Context(), f, f.pin, bytes.NewReader(f.data), f.store, 0,
		func(string) error { return errStreamGuard })
	if err != errStreamGuard || f.begins != 0 {
		t.Fatal("bypassed initial guard")
	}
	streamEmpty(t, f.store, "stream-journals")
}

type verifiedStream struct{ *streamProbe }

func (verifiedStream) VerifiedUploadReadback() bool { return true }
func TestStreamVerifiedReadbackOptIn(t *testing.T) {
	for _, tc := range []struct {
		source  string
		trusted bool
		reads   int
	}{{"content", true, 0}, {"input", true, 1}, {"content", false, 1}} {
		f := newStreamProbe(t)
		f.row.SHA1Source = tc.source
		var p provider.StorageProvider = f
		if tc.trusted {
			p = verifiedStream{f}
		}
		got, err := StreamPublish(t.Context(), p, f.pin, bytes.NewReader(f.data), f.store, config.DefaultChunkBytes, func(string) error { return nil })
		if err != nil || got.SHA1 != f.pin.SHA1 || f.reads != tc.reads || f.stats != 1+tc.reads {
			t.Fatal("unexpected provider proof handling")
		}
	}
	f := newStreamProbe(t)
	f.offset = f.pin.Size
	r := f.row
	r.SHA1Source = "content"
	r.ETag = "different"
	if _, err := verifyReadback(t.Context(), verifiedStream{f}, f.pin, r); err != nil || f.reads != 1 {
		t.Fatal("eTag drift skipped readback")
	}
	r.CTag = "different"
	if _, err := verifyReadback(t.Context(), verifiedStream{f}, f.pin, r); err == nil {
		t.Fatal("accepted different version")
	}
}
