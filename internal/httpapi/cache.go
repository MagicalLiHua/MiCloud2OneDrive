package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/huali/m2od/internal/cache"
	"github.com/huali/m2od/internal/provider"
)

const (
	stateCacheFreshTTL = 60 * time.Second
	maxMediaCacheItem  = 8 << 20 // cache thumbnails and images/clips up to 8 MiB
)

// refreshGroup has one lifetime. Stop closes admission before waiting, including
// for workers spawned by another worker (e.g. dashboard priming).
type refreshGroup struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	wg     sync.WaitGroup
}

func newRefreshGroup(parent context.Context) *refreshGroup {
	ctx, cancel := context.WithCancel(parent)
	return &refreshGroup{ctx: ctx, cancel: cancel}
}
func (g *refreshGroup) start(fn func(context.Context)) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		return false
	}
	g.wg.Go(func() { fn(g.ctx) })
	return true
}
func (g *refreshGroup) stop() {
	g.mu.Lock()
	g.cancel()
	g.mu.Unlock()
	g.wg.Wait()
}

type cachedProvider struct {
	provider.StorageProvider
	states     *cache.StateCache
	prefix     string
	workers    *refreshGroup
	mu         sync.Mutex
	refreshing map[string]bool
}

func wrapStateCache(base provider.StorageProvider, states *cache.StateCache, prefix string, parent context.Context) provider.StorageProvider {
	if parent == nil {
		parent = context.Background()
	}
	return cachedStorage(base, states, prefix, newRefreshGroup(parent))
}
func cachedStorage(base provider.StorageProvider, states *cache.StateCache, prefix string, workers *refreshGroup) provider.StorageProvider {
	if states == nil || base == nil {
		return base
	}
	return &cachedProvider{StorageProvider: base, states: states, prefix: prefix + ":", workers: workers, refreshing: make(map[string]bool)}
}

func decodeSnapshot(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

func (c *cachedProvider) SupportsDeltaFolder() bool {
	if cap, ok := c.StorageProvider.(interface{ SupportsDeltaFolder() bool }); ok {
		return cap.SupportsDeltaFolder()
	}
	_, ok := c.StorageProvider.(provider.DeltaFolderLister)
	return ok
}

func (c *cachedProvider) DeltaFolder(ctx context.Context, req provider.FolderRequest, deltaLink string, limit int) (provider.DeltaResult, *provider.Error) {
	dl, ok := c.StorageProvider.(provider.DeltaFolderLister)
	if !ok {
		return provider.DeltaResult{}, &provider.Error{Status: 501, Stage: "delta", Code: "unsupported"}
	}
	return dl.DeltaFolder(ctx, req, deltaLink, limit)
}

func (c *cachedProvider) VerifiedPutSafe() bool {
	vp, ok := c.StorageProvider.(interface{ VerifiedPutSafe() bool })
	return ok && vp.VerifiedPutSafe()
}

func (c *cachedProvider) GetJSON(ctx context.Context, relPath string, out any) (bool, *provider.Error) {
	key := c.prefix + relPath
	gen := c.states.Generation(key)
	// Even a recently cached mutable head can predate a write from another device.
	head := relPath == "state.json" || strings.HasSuffix(relPath, "/state.json") || strings.HasSuffix(relPath, "-state.json")
	if !head {
		if raw, _, updated, ok := c.states.Load(key); ok && json.Valid(raw) && decodeSnapshot(raw, out) == nil {
			if time.Since(updated) >= stateCacheFreshTTL {
				c.refreshAsync(relPath, key, gen)
			}
			return true, nil
		}
	}
	var doc json.RawMessage
	found, pe := c.StorageProvider.GetJSON(ctx, relPath, &doc)
	if pe != nil {
		return false, pe
	}
	if !found {
		_ = c.states.Publish(key, gen, nil)
		return false, nil
	}
	if decodeSnapshot(doc, out) != nil {
		return false, &provider.Error{Status: 502, Stage: "store", Code: "invalid_json"}
	}
	_ = c.states.Publish(key, gen, doc)
	return true, nil
}

func (c *cachedProvider) PutJSONAtomic(ctx context.Context, relPath string, value any) *provider.Error {
	key := c.prefix + relPath
	unlock := c.states.LockWrite(key)
	defer unlock()
	if pe := c.StorageProvider.PutJSONAtomic(ctx, relPath, value); pe != nil {
		return pe
	}
	if raw, err := json.Marshal(value); err == nil {
		_ = c.states.Save(key, raw, "")
	} else {
		_ = c.states.Delete(key)
	}
	return nil
}

func (c *cachedProvider) refreshAsync(relPath, key string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshing[key] {
		return
	}
	c.refreshing[key] = true
	if !c.workers.start(func(parent context.Context) {
		defer func() { c.mu.Lock(); delete(c.refreshing, key); c.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		var doc json.RawMessage
		found, pe := c.StorageProvider.GetJSON(ctx, relPath, &doc)
		if pe != nil || ctx.Err() != nil {
			return
		}
		if !found {
			doc = nil
		}
		_ = c.states.Publish(key, gen, doc)
	}) {
		delete(c.refreshing, key)
	}
}

// putMediaCache stores a bounded payload without blocking request errors.
func putMediaCache(lru *cache.LRU, key, contentType, etag string, data []byte) {
	if lru == nil || len(data) == 0 || int64(len(data)) > maxMediaCacheItem {
		return
	}
	meta := cache.Meta{ContentType: contentType, Size: int64(len(data)), ETag: etag}
	_ = lru.Put(key, meta, bytes.NewReader(data), maxMediaCacheItem)
}
