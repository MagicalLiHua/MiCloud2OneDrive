package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/huali/m2od/internal/cache"
	"github.com/huali/m2od/internal/provider"
)

const (
	stateCacheFreshTTL = 60 * time.Second
	maxMediaCacheItem  = 8 << 20 // cache thumbnails and images/clips up to 8 MiB
)

// cachedProvider wraps any StorageProvider with an owner-only local StateCache
// so restarts load large JSON snapshots (e.g. gallery/state.json) in milliseconds
// while asynchronously refreshing stale snapshots in the background.
type cachedProvider struct {
	provider.StorageProvider
	states *cache.StateCache
	prefix string
	parent context.Context

	mu         sync.Mutex
	refreshing map[string]bool
}

func wrapStateCache(base provider.StorageProvider, states *cache.StateCache, prefix string, parent context.Context) provider.StorageProvider {
	if states == nil || base == nil {
		return base
	}
	if parent == nil {
		parent = context.Background()
	}
	return &cachedProvider{
		StorageProvider: base,
		states:          states,
		prefix:          prefix + ":",
		parent:          parent,
		refreshing:      make(map[string]bool),
	}
}

func (c *cachedProvider) GetJSON(ctx context.Context, relPath string, out any) (bool, *provider.Error) {
	key := c.prefix + relPath
	if raw, _, updatedAt, ok := c.states.Load(key); ok {
		if err := json.Unmarshal(raw, out); err == nil {
			if time.Since(updatedAt) >= stateCacheFreshTTL {
				c.refreshAsync(relPath, key)
			}
			return true, nil
		}
		_ = c.states.Delete(key)
	}
	found, pe := c.StorageProvider.GetJSON(ctx, relPath, out)
	if pe != nil || !found {
		return found, pe
	}
	if raw, err := json.Marshal(out); err == nil && int64(len(raw)) <= cache.MaxStateBytes {
		_ = c.states.Save(key, raw, "")
	}
	return true, nil
}

func (c *cachedProvider) PutJSONAtomic(ctx context.Context, relPath string, value any) *provider.Error {
	if pe := c.StorageProvider.PutJSONAtomic(ctx, relPath, value); pe != nil {
		return pe
	}
	key := c.prefix + relPath
	if raw, err := json.Marshal(value); err == nil && int64(len(raw)) <= cache.MaxStateBytes {
		_ = c.states.Save(key, raw, "")
	} else {
		_ = c.states.Delete(key)
	}
	return nil
}

func (c *cachedProvider) refreshAsync(relPath, key string) {
	c.mu.Lock()
	if c.refreshing[key] || c.parent.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.refreshing[key] = true
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			delete(c.refreshing, key)
			c.mu.Unlock()
		}()
		rctx, cancel := context.WithTimeout(c.parent, 30*time.Second)
		defer cancel()
		var doc json.RawMessage
		found, pe := c.StorageProvider.GetJSON(rctx, relPath, &doc)
		if pe != nil {
			return
		}
		if !found {
			_ = c.states.Delete(key)
			return
		}
		if len(doc) > 0 && int64(len(doc)) <= cache.MaxStateBytes {
			_ = c.states.Save(key, doc, "")
		}
	}()
}

// putMediaCache stores a bounded payload without blocking request errors.
func putMediaCache(lru *cache.LRU, key, contentType, etag string, data []byte) {
	if lru == nil || len(data) == 0 || int64(len(data)) > maxMediaCacheItem {
		return
	}
	meta := cache.Meta{ContentType: contentType, Size: int64(len(data)), ETag: etag}
	_ = lru.Put(key, meta, bytes.NewReader(data), maxMediaCacheItem)
}
