package gallery

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

// Never expose adapter errors, URLs or local paths to the wire.
var (
	errStreamSession = errors.New("gallery: unsettled upload session")
	errStreamProof   = errors.New("gallery: stream verification failed")
	errStreamGuard   = errors.New("gallery: stream guard denied")
	streamIDPattern  = regexp.MustCompile(`^[a-zA-Z0-9!_.-]{1,256}$`)
)

func streamID(s string) bool {
	return s != "." && !strings.Contains(s, "..") && streamIDPattern.MatchString(s)
}

func streamSeal(v any) string {
	// All inputs consist of strings, integers and ordered JSON structs.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	sum := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	return hex.EncodeToString(sum[:])
}

func streamOperation(p provider.UploadPin) string {
	// Preserve the JS operation ID, including the exact key order.
	q := struct {
		Drive    string `json:"expectedDriveId"`
		Parent   string `json:"targetParentId"`
		Path     string `json:"targetPath"`
		Name     string `json:"expectedName"`
		Size     int64  `json:"expectedSize"`
		SHA1     string `json:"expectedSha1"`
		Conflict string `json:"conflictBehavior"`
	}{p.DriveID, p.TargetParentID, p.TargetPath, p.Name, p.Size, p.SHA1, "fail"}
	return digestTuple("gallery-stream-v1", q)
}

func validStreamPin(p provider.UploadPin) bool {
	if p.Size <= config.DefaultMaxFile || p.Size > config.HardMaxFile || !validSHA1(p.SHA1) ||
		strings.ToLower(p.SHA1) != p.SHA1 || !streamID(p.DriveID) ||
		!streamID(p.TargetParentID) || !safeSegment(p.Name) ||
		len(utf16.Encode([]rune(p.TargetPath+"/"+p.Name))) > 400 {
		return false
	}
	parts := strings.Split(p.TargetPath, "/")
	n := len(parts)
	if n < 4 || parts[n-3] != "gallery" || parts[n-2] != "albums" {
		return false
	}
	for _, part := range parts {
		if !safeSegment(part) {
			return false
		}
	}
	return true
}

type streamBody struct {
	OperationID string  `json:"operationId"`
	Seq         int64   `json:"seq"`
	Stamp       string  `json:"stamp"`
	Phase       string  `json:"phase"`
	Start       int64   `json:"start"`
	Pin         *string `json:"pin"`
}
type streamRecord struct {
	streamBody
	Checksum string `json:"checksum"`
}
type streamLog struct {
	streamBody
	journal  Journal
	previous []byte
}

func (l *streamLog) load(size, step int64) error {
	b, err := l.journal.Last()
	if err != nil {
		return errJournal
	}
	if b == nil {
		return nil
	}
	var r streamRecord
	if len(b) >= streamLineLimit || json.Unmarshal(b, &r) != nil || r.OperationID != l.OperationID ||
		r.Stamp != l.Stamp || r.Seq < 1 || r.Seq >= 1<<53-1 || r.Checksum != streamSeal(r.streamBody) {
		return errJournal
	}
	canonical, _ := json.Marshal(r)
	if !bytes.Equal(b, canonical) {
		return errJournal
	}
	switch r.Phase {
	case "create":
		if r.Start != 0 || r.Pin != nil {
			return errJournal
		}
	case "chunk", "finalize":
		if r.Start < 0 || r.Start >= size || r.Start%step != 0 || r.Pin != nil ||
			(r.Phase == "finalize") != (size-r.Start <= step) {
			return errJournal
		}
	case "committed", "verified":
		if r.Start != 0 || r.Pin == nil || !streamDigest(*r.Pin) {
			return errJournal
		}
	default:
		return errJournal
	}
	l.streamBody, l.previous = r.streamBody, b
	return nil
}

func (l *streamLog) save(phase string, offset int64, pin *string) error {
	l.Seq++
	l.Phase, l.Start, l.Pin = phase, offset, pin
	next, _ := json.Marshal(streamRecord{l.streamBody, streamSeal(l.streamBody)})
	if l.journal.Append(l.previous, next) != nil {
		return errJournal
	}
	l.previous = next
	return nil
}

// Validate all source bytes before issuing a write. Re-reading a changed
// chunk must never send it, even if the original stage was previously valid.
func streamInspect(ctx context.Context, r io.ReaderAt, p provider.UploadPin, buf []byte) ([]string, error) {
	h := sha1.New()
	step := int64(len(buf))
	fingerprints := make([]string, 0, (p.Size+step-1)/step)
	for off := int64(0); off < p.Size; off += step {
		part := buf[:min(p.Size-off, step)]
		if ctx.Err() != nil || !streamReadAt(r, part, off) {
			return nil, errStage
		}
		_, _ = h.Write(part)
		sum := sha256.Sum256(part)
		fingerprints = append(fingerprints, hex.EncodeToString(sum[:]))
	}
	if n, err := r.ReadAt(buf[:1], p.Size); n != 0 || err != io.EOF || hex.EncodeToString(h.Sum(nil)) != p.SHA1 {
		return nil, errStage
	}
	return fingerprints, nil
}

func streamReadAt(r io.ReaderAt, b []byte, off int64) bool {
	n, err := r.ReadAt(b, off)
	return n == len(b) && (err == nil || err == io.EOF)
}

func streamMatches(it provider.Item, p provider.UploadPin) bool {
	return it.OK && !it.IsFolder && streamID(it.ItemID) && it.ItemID != p.TargetParentID &&
		it.DriveID == p.DriveID && it.ParentID == p.TargetParentID && it.Name == p.Name &&
		it.Path == p.TargetPath+"/"+p.Name && it.Size == p.Size &&
		(it.SHA1 == "" || it.SHA1 == p.SHA1) && validTag(it.ETag) && validTag(it.CTag) &&
		!strings.ContainsAny(it.ETag+it.CTag, "*")
}

// VerifiedReadbackProvider opts a trusted session uploader into proof reuse.
// A "content" receipt must mean a full, digest-checked download bracketed by
// version checks. Metadata-only and caller-supplied digests are not proof.
type VerifiedReadbackProvider interface{ VerifiedUploadReadback() bool }

// Some OneDrive accounts expose only QuickXor in stat. The content digest
// below is authoritative; if a SHA1 is present it too must match. Bracket the
// entire read with fresh stats (the metadata eTag may change, cTag may not).
func verifyReadback(ctx context.Context, p provider.StorageProvider, pin provider.UploadPin, receipt provider.Item) (provider.Item, error) {
	var zero provider.Item
	if !streamMatches(receipt, pin) {
		return zero, errStreamProof
	}
	stat := func() (provider.Item, bool) {
		row, e := p.StatByID(ctx, receipt.ItemID)
		return row, e == nil && row.ItemID == receipt.ItemID && row.CTag == receipt.CTag && streamMatches(row, pin)
	}
	first, ok := stat()
	if !ok {
		return zero, errStreamProof
	}
	if verifier, trusted := p.(VerifiedReadbackProvider); trusted && (receipt.SHA1Source == "content" || receipt.SHA1Source == "content_readback") && receipt.SHA1 == pin.SHA1 &&
		first.ETag == receipt.ETag && verifier.VerifiedUploadReadback() && ctx.Err() == nil {
		first.SHA1, first.SHA1Source = pin.SHA1, "content"
		return first, nil
	}
	body, status, _, e := p.OpenContent(ctx, receipt.ItemID, "")
	if e != nil || status != 200 || body == nil {
		if body != nil {
			body.Close()
		}
		return zero, errStreamProof
	}
	h := sha1.New()
	n, err := io.Copy(h, io.LimitReader(body, pin.Size+1))
	if body.Close() != nil || err != nil || n != pin.Size || hex.EncodeToString(h.Sum(nil)) != pin.SHA1 || ctx.Err() != nil {
		return zero, errStreamProof
	}
	fresh, ok := stat()
	if !ok {
		return zero, errStreamProof
	}
	fresh.SHA1, fresh.SHA1Source = pin.SHA1, "content"
	return fresh, nil
}

func streamOffset(r provider.UploadSessionReply, size int64, allowed []int64) (int64, error) {
	if r.State == "active" && r.Receipt == nil && len(r.NextExpectedRanges) == 1 {
		for _, offset := range allowed {
			if offset < size && r.NextExpectedRanges[0] == strconv.FormatInt(offset, 10)+"-" {
				return offset, nil
			}
		}
	}
	return 0, errStreamSession
}

// StreamPublish publishes a >8 MiB sealed snapshot, with one bounded buffer.
// guard("create") consumes the resolved lease once, including on resume.
// guard("chunk"), guard("finalize") and guard("verified") must recheck the
// switch and pinned binding without spending another lease. The caller owns
// source and must always clean it up. Only unfinished operations retain a
// journal; never infer success from a same-name object or repeat UploadBegin.
func StreamPublish(ctx context.Context, p provider.StorageProvider, pin provider.UploadPin, source io.ReaderAt,
	journals JournalFactory, chunkBytes int64, guard func(phase string) error) (item provider.Item, err error) {
	if chunkBytes == 0 {
		chunkBytes = config.DefaultChunkBytes
	}
	if p == nil || source == nil || journals == nil || guard == nil || !validStreamPin(pin) ||
		chunkBytes < 1 || chunkBytes > config.MaxChunkBytes || chunkBytes%config.ChunkAlignment != 0 {
		return item, errStage
	}
	buf := make([]byte, chunkBytes)
	fingerprints, err := streamInspect(ctx, source, pin, buf)
	if err != nil {
		return item, err
	}
	op := streamOperation(pin)
	journal, err := journals.OpenJournal(op)
	if err != nil || journal == nil {
		return item, errJournal
	}
	remove := false
	defer func() {
		failed := remove && journal.Remove() != nil
		if journal.Close() != nil || failed {
			item, err = provider.Item{}, errJournal
		}
	}()
	log := streamLog{journal: journal, streamBody: streamBody{OperationID: op, Stamp: streamSeal(fingerprints)}}
	if err := log.load(pin.Size, chunkBytes); err != nil {
		return item, err
	}
	allowed := []int64{log.Start}
	fresh := log.previous == nil
	if fresh {
		remove = true // no provider call yet
		if err := log.save("create", 0, nil); err != nil {
			return item, err
		}
	} else if log.Phase == "chunk" {
		// A lost reply permits only the previous or the next exact boundary.
		allowed = append(allowed, log.Start+chunkBytes)
	} else if log.Pin != nil {
		allowed = nil // a previously committed version can never be active again
	}
	if ctx.Err() != nil || guard("create") != nil {
		return item, errStreamGuard
	}
	var reply provider.UploadSessionReply
	var remote *provider.Error
	if fresh {
		remove = false
		reply, remote = p.UploadBegin(ctx, op, pin)
	}
	for {
		// After a lost reply ask the operation ledger once. Never retry a
		// mutation here; only a settled exact acknowledgement permits progress.
		if !fresh || remote != nil {
			// A definite rejection (for example, an existing operation) is
			// not evidence this request owns a session.
			if ctx.Err() != nil || remote != nil && remote.Status >= 400 && remote.Status < 500 {
				return item, errStreamSession
			}
			reply, remote = p.UploadStatus(ctx, op)
			fresh = true
		}
		if remote != nil || !reply.OK || !reply.Settled || reply.OperationID != op {
			return item, errStreamSession
		}
		if reply.State == "committed" {
			break
		}
		off, err := streamOffset(reply, pin.Size, allowed)
		if err != nil {
			return item, err
		}
		part := buf[:min(chunkBytes, pin.Size-off)]
		if !streamReadAt(source, part, off) {
			return item, errStage
		}
		sum := sha256.Sum256(part)
		if hex.EncodeToString(sum[:]) != fingerprints[off/chunkBytes] {
			return item, errStage
		}
		next := off + int64(len(part))
		phase := "chunk"
		if next == pin.Size {
			phase = "finalize"
		}
		if err := log.save(phase, off, nil); err != nil {
			return item, err
		}
		if ctx.Err() != nil || guard(phase) != nil {
			return item, errStreamGuard
		}
		reply, remote = p.UploadChunk(ctx, op, off, pin.Size, part)
		allowed = []int64{next}
	}
	if len(reply.NextExpectedRanges) != 0 || reply.Receipt == nil ||
		(log.Phase != "finalize" && log.Pin == nil) {
		return item, errStreamSession
	}
	receipt := *reply.Receipt
	version := digestTuple(receipt.ItemID, receipt.CTag)
	if !streamMatches(receipt, pin) || receipt.SHA1 != pin.SHA1 || (log.Pin != nil && *log.Pin != version) {
		return item, errStreamProof
	}
	if log.Pin == nil {
		if err := log.save("committed", 0, &version); err != nil {
			return item, err
		}
	}
	verified, err := verifyReadback(ctx, p, pin, receipt)
	if err != nil {
		return item, err
	}
	if ctx.Err() != nil || guard("verified") != nil {
		return item, errStreamGuard
	}
	if log.Phase != "verified" {
		if err := log.save("verified", 0, &version); err != nil {
			return item, err
		}
	}
	remove = true
	return verified, nil
}
