package httpapi

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/huali/m2od/internal/cache"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
	"github.com/huali/m2od/internal/provider"
)

type delayedDocument struct {
	statetest.Store
	started, release chan struct{}
}

func (d *delayedDocument) GetJSON(ctx context.Context, path string, out any) (bool, *provider.Error) {
	found, err := d.Store.GetJSON(ctx, path, out)
	close(d.started)
	select {
	case <-d.release:
	case <-ctx.Done():
	}
	return found, err
}
func TestCacheFencesDelayedRemoteReads(t *testing.T) {
	for _, kind := range []string{"foreground", "refresh"} {
		t.Run(kind, func(t *testing.T) {
			sc, err := cache.NewStateCache(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			d := &delayedDocument{started: make(chan struct{}), release: make(chan struct{})}
			d.Docs = map[string][]byte{"item": []byte(`"A"`)}
			c := wrapStateCache(d, sc, "test", t.Context()).(*cachedProvider)
			defer c.workers.stop()
			key := c.prefix + "item"
			done := make(chan struct{})
			if kind == "refresh" {
				c.refreshAsync("item", key, sc.Generation(key))
				close(done)
			} else {
				go func() { defer close(done); var out string; _, _ = c.GetJSON(t.Context(), "item", &out) }()
			}
			<-d.started
			if c.PutJSONAtomic(t.Context(), "item", "B") != nil {
				t.Fatal("commit")
			}
			close(d.release)
			<-done
			c.workers.wg.Wait()
			if raw, _, _, ok := sc.Load(key); !ok || string(raw) != `"B"` {
				t.Fatal("delayed read overwrote commit")
			}
		})
	}
}
func TestCacheFreshHeadsAndExactNumbers(t *testing.T) {
	sc, err := cache.NewStateCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &statetest.Store{Docs: map[string][]byte{}}
	c := wrapStateCache(d, sc, "test", t.Context()).(*cachedProvider)
	defer c.workers.stop()
	for _, path := range []string{"gallery/state.json", "delta/part/state.json", "state.json"} {
		if err := sc.Save(c.prefix+path, []byte(`1`), ""); err != nil {
			t.Fatal(err)
		}
		d.Docs[path] = []byte(`2`)
		var n int
		if ok, pe := c.GetJSON(t.Context(), path, &n); !ok || pe != nil || n != 2 {
			t.Fatal("served obsolete ledger")
		}
	}
	const raw = `{"id": 9007199254740993}`
	d.Docs["doc"] = []byte(raw)
	for range 2 {
		var m map[string]any
		if ok, pe := c.GetJSON(t.Context(), "doc", &m); !ok || pe != nil || m["id"] != json.Number("9007199254740993") {
			t.Fatal("lost integer precision")
		}
		d.FailRead = true
	}
	if b, _, _, ok := sc.Load(c.prefix + "doc"); !ok || string(b) != raw {
		t.Fatal("document was re-encoded")
	}
}

type delayedWrite struct {
	statetest.Store
	committed, release chan struct{}
}

func (d *delayedWrite) PutJSONAtomic(ctx context.Context, path string, v any) *provider.Error {
	pe := d.Store.PutJSONAtomic(ctx, path, v)
	if v == "A" {
		close(d.committed)
		<-d.release
	}
	return pe
}

func TestCacheOrdersOverlappingWrites(t *testing.T) {
	sc, err := cache.NewStateCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := &delayedWrite{committed: make(chan struct{}), release: make(chan struct{})}
	workers := newRefreshGroup(t.Context())
	defer workers.stop()
	write := func(v string) <-chan *provider.Error {
		done := make(chan *provider.Error, 1)
		c := cachedStorage(remote, sc, "same", workers)
		go func() { done <- c.PutJSONAtomic(t.Context(), "doc", v) }()
		return done
	}
	a := write("A")
	<-remote.committed
	b := write("B")
	select {
	case <-b:
		close(remote.release)
		<-a
		t.Fatal("second write passed a pending publication")
	case <-time.After(25 * time.Millisecond):
	}
	close(remote.release)
	if peA, peB := <-a, <-b; peA != nil || peB != nil {
		t.Fatalf("writes: %v %v", peA, peB)
	}
	raw, _, _, ok := sc.Load("same:doc")
	if !ok || string(raw) != `"B"` || string(remote.Docs["doc"]) != string(raw) {
		t.Fatalf("remote=%s cache=%s", remote.Docs["doc"], raw)
	}
}
