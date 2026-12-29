package onedrive

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/huali/m2od/internal/config"
)

func newStorageClient(t *testing.T, handler http.HandlerFunc, opts Options) *Client {
	t.Helper()
	opts.HTTPClient = &http.Client{Transport: graphHandler(handler)}
	opts.Unsigned = opts.HTTPClient
	opts.Region = config.RegionConfig{GraphBase: testGraphURL}
	opts.Tokens = staticToken("test")
	opts.StateDir = t.TempDir()
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStorageAddressing(t *testing.T) {
	for _, tc := range []struct{ drive, namespace, base string }{
		{"", "", "/v1.0/me/drive/root:"},
		{"d/a ?", "root", "/v1.0/drives/d%2Fa%20%3F/root:"},
		{"", "approot", "/v1.0/me/drive/special/approot:"},
		{"drv", "approot", "/v1.0/drives/drv/special/approot:"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.EscapedPath(); got != tc.base+"/My%20Cloud/docs/a%20b:/content" {
					t.Errorf("wrong path: %s", got)
				}
				switch {
				case r.Method == http.MethodGet:
					io.WriteString(w, "true")
				case r.Method == http.MethodPut && r.Header.Get("Content-Type") == "application/json":
					if tc.namespace == "approot" {
						w.WriteHeader(http.StatusCreated)
					} else {
						w.WriteHeader(http.StatusOK)
					}
				case r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*":
					w.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected request: %s", r.Method)
				}
			}, Options{DriveID: tc.drive, StorageNamespace: tc.namespace, AppFolderRoot: "My Cloud"})
			const path = "docs/a b"
			var value bool
			if ok, e := c.GetJSON(t.Context(), path, &value); e != nil || !ok || !value {
				t.Fatalf("GetJSON: %v %v", ok, e)
			}
			if e := c.PutJSONAtomic(t.Context(), path, true); e != nil {
				t.Fatal(e)
			}
			if e := c.PutBytes(t.Context(), path, []byte("test"), ""); e != nil {
				t.Fatal(e)
			}
		})
	}
	if _, err := New(Options{Tokens: staticToken("test"), StateDir: t.TempDir(), StorageNamespace: "bad"}); err == nil {
		t.Fatal("accepted invalid namespace")
	}
}

func TestPutBytesPreconditionReadback(t *testing.T) {
	data := []byte("test")
	digest := strings.ToUpper(fmt.Sprintf("%x", sha1.Sum(data)))
	for _, tc := range []struct {
		name, digest, stored string
		match                bool
	}{
		{"same", digest, "test", true},
		{"wrong digest", digest, "rest", false},
		{"short", digest, "tes", false},
		{"long", digest, "tests", false},
		{"no digest", "", "test", true},
		{"different without digest", "", "rest", false},
		{"read failed", digest, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPut:
					w.WriteHeader(http.StatusPreconditionFailed)
				case r.URL.Path == "/signed":
					if r.Header.Get("Authorization") != "" {
						t.Error("bearer forwarded")
					}
					w.(http.Flusher).Flush() // Force unknown Content-Length.
					io.WriteString(w, tc.stored)
				case tc.stored == "":
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root:/MiCloud/file:/content":
					http.Redirect(w, r, "https://test.files.1drv.com/signed", http.StatusFound)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, Options{})
			e := c.PutBytes(t.Context(), "file", data, tc.digest)
			if (e == nil) != tc.match || e != nil && e.Status != 412 {
				t.Fatalf("unexpected retry result: %v", e)
			}
		})
	}
}

func TestGetJSONLimit(t *testing.T) {
	const limit = 16 << 20
	raw := append([]byte("true"), bytes.Repeat([]byte{' '}, limit-4)...)
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(raw)
		if strings.Contains(r.URL.Path, "oversize") {
			io.WriteString(w, " ")
		}
	}, Options{})
	var value bool
	if ok, e := c.GetJSON(t.Context(), "exact", &value); e != nil || !ok || !value {
		t.Fatalf("16 MiB read: %v %v", ok, e)
	}
	if ok, e := c.GetJSON(t.Context(), "oversize", &value); e == nil || e.Status != 413 || ok {
		t.Fatalf("16 MiB + 1 read: %v %v", ok, e)
	}
}

func TestDecodedParentPath(t *testing.T) {
	g := graphItem{ID: "id", Name: "100% real"}
	g.Parent.Path = "/drives/id/root:/My%20Cloud/%E7%9B%B8%E5%86%8C/a+b/%2520"
	if it, e := g.toItem(""); e != nil || it.Path != "My Cloud/相册/a+b/%20/100% real" {
		t.Fatalf("decoded path: %q, err=%v", it.Path, e)
	}
}

func TestGetJSONExactNumbersAndWholeDocument(t *testing.T) {
	const doc = `{"id":9007199254740993}`
	payload := doc + "\n"
	c := newStorageClient(t, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, payload)
	}, Options{})
	var out map[string]any
	if ok, pe := c.GetJSON(t.Context(), "doc.json", &out); pe != nil || !ok || out["id"] != json.Number("9007199254740993") {
		t.Fatalf("lost precision: %v %v", out, pe)
	}
	for _, suffix := range []string{" {}", " null", " invalid"} {
		payload = doc + suffix
		if ok, pe := c.GetJSON(t.Context(), "doc.json", &out); ok || pe == nil || pe.Code != "invalid_json" {
			t.Fatalf("trailing %q: %v %v", suffix, ok, pe)
		}
	}
}
