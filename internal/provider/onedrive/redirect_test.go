package onedrive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/huali/m2od/internal/config"
	"github.com/huali/m2od/internal/provider"
)

func TestDownloadURLRegions(t *testing.T) {
	for _, tc := range []struct {
		region, custom, raw string
		ok                  bool
	}{
		{"global", "", "https://A.FILES.1drv.Com:443/get", true},
		{"global", "", "https://a-mediap.svc.ms/get", true},
		{"global", "", "https://org.sharepoint.com/get", true},
		{"global", "", "https://cdn.spo-msedge.net/get", true},
		{"global", "", "https://my.microsoftpersonalcontent.com/get", true},
		{"china", "", "https://org.sharepoint.cn/get", true},
		{"21vianet", "", "https://a.files.1drv.cn/get", true},
		{"china", "", "https://cdn.files.1drv.com/get", false},
		{"global", "", "https://org.sharepoint.cn/get", false},
		{"global", "SHAREPOINT.CN:443", "https://org.sharepoint.cn/get", true},
		{"global", "", "https://evil.example.com/get", false},
		{"global", "", "https://badfiles.1drv.com/get", false},
		{"global", "", "https://svc.ms.example.com/get", false},
		{"global", "", "http://svc.ms/get", false},
		{"global", "", "https://svc.ms:444/get", false},
		{"global", "", "https://user@svc.ms/get", false},
		{"global", "", "https://svc.ms/get#", false},
		{"global", "", "https://svc.ms/get ", false},
		{"global", "", "https://svc.ms/get\n", false},
		{"global", "", "https://a..svc.ms/get", false},
	} {
		if (ValidateDownloadURL(tc.raw, tc.region, tc.custom) == nil) != tc.ok {
			t.Errorf("unexpected validation for %s fixture, wanted ok=%t", tc.region, tc.ok)
		}
	}
	c := &Client{region: config.RegionConfig{UploadHost: "upload.example.org"}}
	if c.trustedUploadURL("https://a.files.1drv.com/get") || !c.trustedUploadURL("https://a.upload.example.org/get") {
		t.Fatal("upload policy is not isolated")
	}
}

func graphRequest(t *testing.T, r *http.Request) bool {
	t.Helper()
	if r.URL.Hostname() == "127.0.0.1" {
		if r.Header.Get("Authorization") == "" || len(r.Header.Values("Range")) != 0 {
			t.Error("expected authorized Graph GET without Range")
		}
		return true
	}
	if len(r.Header.Values("Authorization")) != 0 || r.URL.Hostname() == "" {
		t.Error("invalid unsigned request")
	}
	return false
}

func TestRedirectChainAndLocalSlice(t *testing.T) {
	for _, tc := range []struct {
		header, want string
		status       int
	}{{"", "abcdef", 200}, {"bytes=1-3", "bcd", 206}, {"bytes=3-", "def", 206}} {
		calls := 0
		c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if graphRequest(t, r) {
				http.Redirect(w, r, "https://A.FILES.1drv.Com:443/one", 302)
				return
			}
			if r.Header.Get("Range") != tc.header {
				t.Error("lost signed Range")
			}
			switch calls {
			case 2:
				http.Redirect(w, r, "https://a-mediap.svc.ms/two", 307)
			case 3:
				http.Redirect(w, r, "https://c.spo-msedge.net/three?q=private", 308)
			default:
				w.Header().Set("Content-Length", "6")
				io.WriteString(w, "abcdef")
			}
		}, Options{DownloadConcurrency: 1})
		body, st, _, pe := c.OpenContent(t.Context(), "item", tc.header)
		if pe != nil {
			t.Fatal(pe)
		}
		got, err := io.ReadAll(body)
		body.Close()
		if err != nil || string(got) != tc.want || st != tc.status || calls != 4 || c.LastDownloadHost() != "c.spo-msedge.net" {
			t.Fatalf("chain result: %d %d %d %v", st, len(got), calls, err)
		}
	}
	for _, tc := range []struct {
		next  string
		calls int
	}{{"https://evil.example.com/rejected", 2}, {"https://org.sharepoint.com/loop", 4}} {
		calls := 0
		c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if graphRequest(t, r) {
				http.Redirect(w, r, "https://a.files.1drv.com/start", 302)
				return
			}
			http.Redirect(w, r, tc.next, 302)
		}, Options{DownloadConcurrency: 4})
		if _, _, _, pe := c.OpenContent(t.Context(), "item", ""); pe == nil || calls != tc.calls {
			t.Fatalf("unsafe redirect: calls=%d", calls)
		}
	}
}

func TestGraphDirectPartialRestart(t *testing.T) {
	data := bytes.Repeat([]byte("abc"), 2<<20)
	calls := 0
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if !graphRequest(t, r) {
			t.Fatal("expected only Graph requests")
		}
		if calls == 1 {
			w.Header().Set("Content-Range", fmtRange(0, parallelPartBytes-1, int64(len(data))))
			w.WriteHeader(206)
			w.Write(data[:parallelPartBytes])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Write(data)
	}, Options{DownloadConcurrency: 4})
	for _, tc := range []struct {
		span string
		want []byte
	}{{"", data}, {"bytes=17-26", data[17:27]}, {"bytes=1024-", data[1024:]}} {
		body, _, _, pe := c.OpenContent(t.Context(), "item", tc.span)
		if pe != nil {
			t.Fatal(pe)
		}
		got, err := io.ReadAll(body)
		body.Close()
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("direct content mismatch: %v", err)
		}
	}
	if calls != 4 {
		t.Fatalf("Graph calls %d", calls)
	}
}

func TestProbeAndPartConsistency(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), 1<<20)
	for _, mode := range []string{"total", "length", "short", "extra", "empty", "weak", "weak-change", "missing-part-tag", "weak-part-tag"} {
		t.Run(mode, func(t *testing.T) {
			single := 0
			c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
				if graphRequest(t, r) {
					http.Redirect(w, r, "https://org.sharepoint.com/signed", 302)
					return
				}
				h := w.Header()
				h.Set("ETag", `"v1"`)
				if r.Header.Get("Range") == "" {
					single++
					if mode == "weak" {
						h.Set("ETag", `W/"v1"`)
					}
					w.Write(data)
					return
				}
				part, ok := parseSimpleRange(r.Header.Get("Range"))
				if !ok {
					t.Error("invalid part")
					w.WriteHeader(400)
					return
				}
				total := int64(len(data))
				n := part.end - part.start + 1
				if part.start == 0 {
					switch mode {
					case "length":
						h.Set("Content-Length", fmt.Sprint(n+1))
					case "short":
						n--
					case "extra":
						n++
					case "empty":
						h.Del("ETag")
					case "weak", "weak-change":
						h.Set("ETag", `W/"v1"`)
					}
				} else {
					if r.Header.Get("If-Match") != `"v1"` {
						t.Error("missing part precondition")
					}
					switch mode {
					case "total":
						total++
					case "missing-part-tag":
						h.Del("ETag")
					case "weak-part-tag":
						h.Set("ETag", `W/"v1"`)
					}
				}
				h.Set("Content-Range", fmtRange(part.start, part.end, total))
				w.WriteHeader(206)
				w.Write(data[part.start : part.start+n])
			}, Options{DownloadConcurrency: 2})
			body, _, _, pe := c.OpenContent(t.Context(), "item", "")
			if mode == "length" || mode == "weak-change" {
				if pe == nil {
					body.Close()
					t.Fatal("accepted invalid probe or changed tag")
				}
				return
			}
			if pe != nil {
				t.Fatal(pe)
			}
			got, err := io.ReadAll(body)
			body.Close()
			if mode == "total" || strings.HasSuffix(mode, "part-tag") {
				if err == nil {
					t.Fatal("accepted inconsistent part")
				}
				return
			}
			if err != nil || !bytes.Equal(data, got) || single != 1 {
				t.Fatalf("fallback count %d, bytes %d, err %v", single, len(got), err)
			}
		})
	}
}

func TestProbeRefreshFallback(t *testing.T) {
	for _, code := range []int{401, 403, 404, 410, 416} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			graphs, ranges := 0, 0
			c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
				if graphRequest(t, r) {
					graphs++
					http.Redirect(w, r, "https://a.files.1drv.com/signed", 302)
					return
				}
				if r.Header.Get("Range") != "" {
					ranges++
					w.WriteHeader(code)
					return
				}
				w.Header().Set("Content-Length", "4")
				io.WriteString(w, "full")
			}, Options{DownloadConcurrency: 3})
			span, want := "", "full"
			if code == 416 {
				span, want = "bytes=1-", "ull"
			}
			body, _, _, pe := c.OpenContent(t.Context(), "item", span)
			if pe != nil {
				t.Fatal(pe)
			}
			got, err := io.ReadAll(body)
			body.Close()
			if err != nil || string(got) != want || graphs != 2 || ranges != 2 {
				t.Fatalf("graphs=%d ranges=%d err=%v", graphs, ranges, err)
			}
		})
	}
}

func TestRefreshIndependentOfRetryBudget(t *testing.T) {
	graphs, parts := 0, 0
	data := make([]byte, parallelPartBytes)
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if graphRequest(t, r) {
			graphs++
			http.Redirect(w, r, fmt.Sprintf("https://a.files.1drv.com/%d", graphs), 302)
			return
		}
		part, _ := parseSimpleRange(r.Header.Get("Range"))
		if part.start > 0 {
			parts++
			switch parts {
			case 1, 2:
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(503)
				return
			case 3:
				w.WriteHeader(410)
				return
			}
			if r.URL.Path != "/2" {
				t.Error("stale URL")
			}
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", fmtRange(part.start, part.end, 4<<20))
		w.WriteHeader(206)
		w.Write(data)
	}, Options{DownloadConcurrency: 2})
	body, _, _, pe := c.OpenContent(t.Context(), "item", "")
	if pe != nil {
		t.Fatal(pe)
	}
	n, err := io.Copy(io.Discard, body)
	body.Close()
	if err != nil || n != 4<<20 || graphs != 2 || parts != 4 {
		t.Fatalf("retry count %d %d %v", graphs, parts, err)
	}
	if retryDelay("62", 0) != 5*time.Second || retryDelay("1", 0) != time.Second || retryDelay(time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), 0) != 5*time.Second {
		t.Fatal("Retry-After not bounded")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c = newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if graphRequest(t, r) {
			http.Redirect(w, r, "https://a.files.1drv.com/signed", 302)
			return
		}
		cancel()
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
	}, Options{DownloadConcurrency: 2})
	start := time.Now()
	if _, _, _, pe = c.OpenContent(ctx, "item", ""); pe == nil || time.Since(start) > time.Second {
		t.Fatal("ignored cancellation")
	}
}

func TestBoundContinuation(t *testing.T) {
	const next = testGraphURL + "/v1.0/drives/drv/items/folder/children?$skiptoken=next"
	resolves, pages := 0, 0
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/root:/") {
			resolves++
			io.WriteString(w, `{"id":"folder","name":"Camera","folder":{},"parentReference":{"driveId":"drv"}}`)
			return
		}
		pages++
		if pages == 1 {
			fmt.Fprintf(w, `{"value":[],"@odata.nextLink":%q}`, next)
			return
		}
		io.WriteString(w, `{"value":[{"id":"item","name":"pic","parentReference":{"id":"folder","driveId":"drv","path":"/drive/root:/Camera"}}]}`)
	}, Options{})
	opts := provider.ListOptions{FolderPath: "Camera"}
	page, pe := c.ListPage(t.Context(), opts)
	if pe != nil {
		t.Fatal(pe)
	}
	opts.Cursor = page.Cursor
	page, pe = c.ListPage(t.Context(), opts)
	if pe != nil || resolves != 1 || pages != 2 || len(page.Items) != 1 || page.Items[0].Path != "Camera/pic" {
		t.Fatalf("continuation %d %d %v", resolves, pages, pe)
	}
	opts.Cursor = strings.Replace(next, "folder", "other", 1)
	if _, pe = c.ListPage(t.Context(), opts); pe == nil || pages != 2 || resolves != 2 {
		t.Fatal("unverified continuation trusted")
	}
}

func TestValidChildrenLinkFormats(t *testing.T) {
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {}, Options{})
	const (
		driveID  = "0123456789ABCDEF"
		folderID = "0123456789ABCDEF!1234"
	)
	for _, okURL := range []string{
		testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/children?$skiptoken=abc",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/0123456789ABCDEF%211234/children?$skiptoken=abc",
		testGraphURL + "/v1.0/me/drive/items/" + folderID + "/children?$skiptoken=abc",
		testGraphURL + "/v1.0/drives('" + driveID + "')/items('" + folderID + "')/children?$skiptoken=abc",
	} {
		if !c.validChildrenLink(okURL, folderID, driveID) {
			t.Fatalf("rejected valid nextLink: %s", okURL)
		}
	}
	for _, badURL := range []string{
		"https://evil.invalid/v1.0/drives/" + driveID + "/items/" + folderID + "/children?$skiptoken=abc",
		testGraphURL + "/v1.0/drives/other/items/" + folderID + "/children?$skiptoken=abc",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/other/children?$skiptoken=abc",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/children",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/" + folderID + "/children?$skiptoken=abc#frag",
		testGraphURL + "/v1.0/drives/" + driveID + "/items/..%2f" + folderID + "/children?$skiptoken=abc",
		testGraphURL + "/v1.0/drives('other')/items('" + folderID + "')/children?$skiptoken=abc",
	} {
		if c.validChildrenLink(badURL, folderID, driveID) {
			t.Fatalf("accepted invalid nextLink: %s", badURL)
		}
	}
}

func TestControlResponseDrained(t *testing.T) {
	data := strings.NewReader(`{"ok":true}`)
	c, err := New(Options{Tokens: staticToken("test"), StateDir: t.TempDir(), HTTPClient: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		r.Body.Close()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(data)}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	if pe := c.PutJSONAtomic(t.Context(), "state.json", true); pe != nil || data.Len() != 0 {
		t.Fatalf("unread=%d err=%v", data.Len(), pe)
	}
}

func TestIncompleteInlineOnRefresh(t *testing.T) {
	for _, mode := range []string{"probe", "single", "repeated"} {
		t.Run(mode, func(t *testing.T) {
			graphs := 0
			span, want := "", "abcdef"
			if mode == "single" {
				span, want = "bytes=2-4", "cde"
			}
			c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
				if graphRequest(t, r) {
					graphs++
					switch {
					case graphs == 1:
						http.Redirect(w, r, "https://a.files.1drv.com/expired", 302)
					case graphs == 2 || mode == "repeated":
						w.Header().Set("Content-Range", "bytes 0-0/6")
						w.WriteHeader(206)
						io.WriteString(w, "a")
					case mode == "probe":
						http.Redirect(w, r, "https://a.files.1drv.com/fresh", 302)
					default:
						w.Header().Set("Content-Length", "6")
						io.WriteString(w, "abcdef")
					}
					return
				}
				if r.URL.Path == "/expired" {
					w.WriteHeader(403)
					return
				}
				if r.Header.Get("Range") != span {
					t.Error("restarted using speculative range")
				}
				io.WriteString(w, "abcdef")
			}, Options{DownloadConcurrency: 3})
			body, _, _, pe := c.OpenContent(t.Context(), "item", span)
			if graphs != 3 {
				t.Fatalf("Graph calls=%d, want one restart", graphs)
			}
			if mode == "repeated" {
				if pe == nil {
					body.Close()
					t.Fatal("accepted a second incomplete prefix")
				}
				return
			}
			if pe != nil {
				t.Fatal(pe)
			}
			defer body.Close()
			got, err := io.ReadAll(body)
			if err != nil || string(got) != want {
				t.Fatalf("got %q: %v", got, err)
			}
		})
	}
}

func TestPublishedPartRejectsInlineRefresh(t *testing.T) {
	graphs := 0
	first := make([]byte, parallelPartBytes)
	c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if graphRequest(t, r) {
			graphs++
			if graphs == 1 {
				http.Redirect(w, r, "https://a.files.1drv.com/signed", 302)
				return
			}
			w.Header().Set("Content-Range", "bytes 0-0/4194304")
			w.WriteHeader(206)
			io.WriteString(w, "x")
			return
		}
		part, _ := parseSimpleRange(r.Header.Get("Range"))
		if part.start > 0 {
			w.WriteHeader(410)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", fmtRange(part.start, part.end, 4<<20))
		w.WriteHeader(206)
		w.Write(first)
	}, Options{DownloadConcurrency: 2})
	body, _, _, pe := c.OpenContent(t.Context(), "item", "")
	if pe != nil {
		t.Fatal(pe)
	}
	n, err := io.Copy(io.Discard, body)
	body.Close()
	if err == nil || n != parallelPartBytes || graphs != 2 {
		t.Fatalf("post-publication restart: graphs=%d bytes=%d err=%v", graphs, n, err)
	}
}

func TestSignedDownloadIdleWatchdog(t *testing.T) {
	for _, mode := range []string{"stall", "progress", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newStorageClient(t, func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "https://a.files.1drv.com/signed", 302)
				}, Options{})
				c.downloadIdle = 10 * time.Millisecond
				reader, writer := io.Pipe()
				defer writer.Close()
				c.downloadHTTP.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: reader}, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				body, _, _, pe := c.OpenContent(ctx, "item", "")
				if pe != nil {
					t.Fatal(pe)
				}
				defer body.Close()
				start := time.Now()
				switch mode {
				case "progress":
					go func() {
						defer writer.Close()
						for range 6 {
							time.Sleep(c.downloadIdle / 2)
							if _, err := io.WriteString(writer, "x"); err != nil {
								return
							}
						}
					}()
				case "cancel":
					time.AfterFunc(c.downloadIdle/2, cancel)
				}
				got, err := io.ReadAll(body)
				elapsed := time.Since(start)
				switch mode {
				case "progress":
					if err != nil || string(got) != "xxxxxx" || elapsed <= c.downloadIdle {
						t.Fatalf("progressing body stopped after %v: %q %v", elapsed, got, err)
					}
				case "stall":
					if !errors.Is(err, errDownloadIdle) || elapsed != c.downloadIdle {
						t.Fatalf("idle timeout after %v: %v", elapsed, err)
					}
				case "cancel":
					if !errors.Is(err, context.Canceled) || elapsed >= c.downloadIdle {
						t.Fatalf("cancel after %v: %v", elapsed, err)
					}
				}
			})
		})
	}
}

func TestInlineGraphDownloadWatchdog(t *testing.T) {
	for _, mode := range []string{"item", "storage", "stall", "json"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader, writer := io.Pipe()
				defer writer.Close()
				const controlTimeout = 5 * time.Second
				client := &http.Client{Timeout: controlTimeout, Transport: testTransport(func(r *http.Request) (*http.Response, error) {
					if !graphRequest(t, r) {
						t.Fatal("unexpected redirect")
					}
					return &http.Response{StatusCode: 200, Body: reader}, nil
				})}
				c, err := New(Options{
					Tokens: staticToken("test"), StateDir: t.TempDir(),
					Region: config.RegionConfig{GraphBase: testGraphURL}, HTTPClient: client,
				})
				if err != nil {
					t.Fatal(err)
				}
				c.downloadIdle = 10 * time.Second
				start := time.Now()
				if mode == "json" {
					var doc any
					if _, e := c.GetJSON(t.Context(), "notes/media.json", &doc); e == nil || time.Since(start) != controlTimeout {
						t.Fatal("lost control timeout", e, time.Since(start))
					}
					return
				}
				open := c.OpenContent
				if mode == "storage" {
					open = c.OpenStorageContent
				}
				body, _, _, pe := open(t.Context(), "item", "")
				if pe != nil {
					t.Fatal(pe)
				}
				defer body.Close()
				if mode != "stall" {
					go func() {
						defer writer.Close()
						for range 6 {
							time.Sleep(3 * time.Second)
							if _, err := io.WriteString(writer, "x"); err != nil {
								return
							}
						}
					}()
				}
				got, err := io.ReadAll(body)
				elapsed := time.Since(start)
				if mode == "stall" {
					if !errors.Is(err, errDownloadIdle) || elapsed != c.downloadIdle {
						t.Fatalf("inline stall after %v: %v", elapsed, err)
					}
				} else if err != nil || string(got) != "xxxxxx" || elapsed <= c.downloadIdle {
					t.Fatalf("inline transfer after %v: %q %v", elapsed, got, err)
				}
			})
		})
	}
}
