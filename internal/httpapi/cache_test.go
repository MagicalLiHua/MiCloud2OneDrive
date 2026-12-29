package httpapi

import (
	"context"
	"encoding/json"
	"github.com/huali/m2od/internal/cache"
	"github.com/huali/m2od/internal/protocol/micloudsync/state/statetest"
	"github.com/huali/m2od/internal/provider"
	"testing"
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
