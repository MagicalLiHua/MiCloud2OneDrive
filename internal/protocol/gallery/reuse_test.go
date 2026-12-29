package gallery

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/provider"
)

// APP1 Exif, one component frame, SOS, stuffed 0xff, EOI. Shortening the TIFF
// by eight bytes leaves exactly eight bytes from the original suffix.
func reuseFixture(t *testing.T) ([]byte, []byte) {
	t.Helper()
	frame, err := hex.DecodeString("ffc0000b080001000101011100ffda0008010100003f00aa00ff00bbbbaabbbbbbbbbbbbaabbffd9")
	if err != nil {
		t.Fatal(err)
	}
	makeJPEG := func(n int) []byte {
		b := []byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(n + 12), 'E', 'x', 'i', 'f', 0, 0, 'I', 'I', 42, 0}
		b = append(b, bytes.Repeat([]byte{3}, n)...)
		return append(b, frame...)
	}
	remote := makeJPEG(22)
	local := append(makeJPEG(14), remote[len(remote)-8:]...)
	return local, remote
}

func TestReuseRecipeRoundTrip(t *testing.T) {
	local, remote := reuseFixture(t)
	for _, flip := range []bool{false, true} {
		if flip {
			local, remote = bytes.Clone(remote), local
			binary.BigEndian.PutUint32(local[12:], reuseBig)
		}
		original := bytes.Clone(remote)
		r, err := BuildRecipe(local, remote)
		if err != nil || has(r, "flip") != flip {
			t.Fatalf("flip=%v recipe=%v error=%v", flip, r, err)
		}
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		v, err := ParseUniqueJSON(raw)
		if err != nil {
			t.Fatal(err)
		}
		got, err := RestoreJPEG(remote, v.(Row), reuseSHA(local))
		if err != nil || !bytes.Equal(got, local) || !bytes.Equal(remote, original) {
			t.Fatal("not an exact, nonmutating round-trip")
		}
		if flip {
			r["flip"] = false
			if _, err := RestoreJPEG(remote, r, reuseSHA(local)); err == nil {
				t.Fatal("explicit false flip accepted")
			}
		}
	}
}

func TestReuseMetadataOnlyProof(t *testing.T) {
	local, remote := reuseFixture(t)
	r, err := BuildRecipe(local, remote)
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range []int{0, 6, len(remote) - 13, len(remote) - 1} {
		bad := bytes.Clone(remote)
		bad[pos] ^= 1
		if _, err := BuildRecipe(local, bad); err == nil {
			t.Fatalf("accepted non-metadata change at %d", pos)
		}
		if _, err := RestoreJPEG(bad, r, reuseSHA(local)); err == nil {
			t.Fatal("remote digest mismatch accepted")
		}
	}
	for i := 0; i < len(remote); i++ {
		if _, ok := reuseParts(remote[:i]); ok {
			t.Fatalf("accepted truncated JPEG length %d", i)
		}
	}
	a, b := bytes.Clone(remote), bytes.Clone(remote)
	copy(a[16:], []byte{0xff, 0xd8, 0xff, 0xe0})
	copy(b[16:], []byte{0xff, 0xd8, 0xff, 0xe0})
	a[21]++
	if _, err := BuildRecipe(a, b); err == nil {
		t.Fatal("accepted embedded thumbnail change")
	}
	bad := append(bytes.Clone(remote[:38]), remote[2:]...)
	if _, ok := reuseParts(bad); ok {
		t.Fatal("accepted multiple TIFF bodies")
	}
	if _, err := BuildRecipe(remote, remote); err == nil {
		t.Fatal("equal hash accepted as reuse")
	}
}

func TestReuseForgedRecipe(t *testing.T) {
	local, remote := reuseFixture(t)
	recipe, err := BuildRecipe(local, remote)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []any{
		[]any{[]any{0, 1 << 24}}, []any{[]any{0, 6, 4}}, []any{}, []any{256}, []any{-1},
		[]any{[]any{0, 0}}, []any{[]any{-1, 6}}, []any{[]any{1, 22}}, []any{[]any{"0", 14}},
		[]any{[]any{0.5, 14}}, []any{[]any{0, 6}, false}, make([]any, 769),
	} {
		r := maps.Clone(recipe)
		r["ops"] = bad
		if _, err := RestoreJPEG(remote, r, reuseSHA(local)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	for _, bad := range []Row{{"extra": true}, {"flip": false}, {"v": "1"}, {"remoteSha1": reuseSHA(local)}} {
		r := maps.Clone(recipe)
		maps.Copy(r, bad)
		if _, err := RestoreJPEG(remote, r, reuseSHA(local)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if _, err := RestoreJPEG(remote, recipe, strings.Repeat("0", 40)); err == nil {
		t.Fatal("accepted wrong restored SHA1")
	}
}

type reuseProvider struct {
	*lookupFixture
	raw           []byte
	status, reads int
	duringRead    func()
}

func (f *reuseProvider) OpenContent(_ context.Context, id, rng string) (io.ReadCloser, int, map[string]string, *provider.Error) {
	f.reads++
	if id != f.file.ItemID || rng != "" {
		f.t.Fatal("expected full read of pinned ID")
	}
	if f.duringRead != nil {
		f.duringRead()
	}
	return io.NopCloser(bytes.NewReader(f.raw)), f.status, nil, nil
}

func reusePinFixture(t *testing.T) (*reuseProvider, Row) {
	t.Helper()
	local, remote := reuseFixture(t)
	recipe, err := BuildRecipe(local, remote)
	if err != nil {
		t.Fatal(err)
	}
	f := &reuseProvider{lookupFixture: newLookupFixture(t, false), raw: remote, status: 200}
	f.lookup.provider = f
	f.q.Size, f.q.SHA1 = int64(len(local)), reuseSHA(local)
	f.file.Size, f.file.SHA1 = int64(len(remote)), reuseSHA(remote)
	f.showFile()
	pin := Row{"queryHash": digestTuple(f.q.AlbumLocalFile, f.q.FileName, f.q.SHA1, f.q.Size),
		"localSha1": f.q.SHA1, "remoteSha1": f.file.SHA1, "remoteItemId": f.file.ItemID, "size": f.q.Size,
		"eTag": f.file.ETag, "cTag": f.file.CTag, "recipe": recipe}
	return f, pin
}

func (f *reuseProvider) verify(pin Row) (provider.Item, error) {
	return VerifyReusePin(f.t.Context(), f.lookup, f.q, pin,
		func() (Target, AlbumData, error) { return f.target, f.data, nil },
		func() *Claims { return f.idx })
}

func TestReuseOperatorOnlyFullProof(t *testing.T) {
	f, pin := reusePinFixture(t)
	item, err := f.verify(pin)
	if err != nil || item != f.file || len(f.stats) != 2 || f.reads != 1 || len(f.lists) != 1 || len(f.data.Published) != 0 {
		t.Fatalf("wrong proof: %+v %v", item, err)
	}
	f.hold() // normal lookup must still reject the SHA-1 mismatch
	for field := range pin {
		r := maps.Clone(pin)
		delete(r, field)
		if _, err := f.verify(r); !errors.Is(err, errReusePin) {
			t.Fatalf("missing field %q accepted", field)
		}
	}
}

func TestReuseRejectsConflictsAndDrift(t *testing.T) {
	for _, kind := range []string{"tuple", "id", "tag", "status", "hash", "restored", "oversize", "partial", "changed", "state", "owner", "local claim", "duplicate content", "untrusted"} {
		t.Run(kind, func(t *testing.T) {
			f, pin := reusePinFixture(t)
			switch kind {
			case "tuple":
				f.q.AlbumLocalFile = strings.ToLower(f.q.AlbumLocalFile)
			case "id":
				pin["remoteItemId"] = "different"
			case "tag":
				pin["eTag"] = "other"
			case "status":
				f.status = 206
			case "hash":
				f.raw[16]++
			case "restored":
				pin["recipe"].(Row)["ops"] = []any{[]any{0, 13}}
			case "oversize":
				f.raw = append(f.raw, 1)
			case "partial":
				f.raw = f.raw[:len(f.raw)-1]
			case "changed":
				f.duringRead = func() { f.file.ETag = "changed" }
			case "state":
				f.duringRead = func() { f.setClaims(map[string]Row{}) }
			case "owner":
				f.setClaims(map[string]Row{"a": {"claimId": "file", "status": "deleted"}})
			case "local claim":
				f.setClaims(map[string]Row{"a": {"sha1": f.q.SHA1, "size": f.q.Size, "status": "deleted"}})
			case "duplicate content":
				p := f.pages[""]
				other := f.file
				other.ItemID, other.Name, other.Path, other.SHA1 = "different", "other.jpg", "", f.q.SHA1
				p.Items = append(p.Items, other)
				f.pages[""] = p
				f.folder.ChildCount++
			case "untrusted":
				pin["extra"] = true
			}
			it, err := f.verify(pin)
			if it.ItemID != "" || !errors.Is(err, errReusePin) {
				t.Fatalf("unexpected proof: %+v %v", it, err)
			}
		})
	}
}
