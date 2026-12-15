// Package cache stores upstream responses keyed by a hash of the user, the
// model and the request body, so an identical request is answered without
// a provider call. Each user has their own entries (see Key). MemoryCache (this file) is per
// process; RedisCache is shared between instances. The TTL comes from
// settings on every Set.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// Cache stores raw response bytes keyed by a request fingerprint.
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
}

// Key hashes userID, model and payload into a cache key. Callers pass the
// parsed body minus fields that don't change the answer. It is stable
// because json.Marshal sorts map keys.
//
// userID is in the key so one user is never served another user's
// answer, and an X-Cache: HIT never tells a user that someone else sent
// the same prompt. The cost is fewer hits when users share prompts. To go
// back to one cache shared by everyone (0.1.2 behaviour), drop userID
// from the hash here and warn about it in docs/guide/how-it-works.html#caching.
func Key(userID, model string, payload any) string {
	h := sha256.New()
	h.Write([]byte(userID))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	if b, err := json.Marshal(payload); err == nil {
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type memoryEntry struct {
	value   []byte
	expires time.Time
}

// MemoryCache is an in-process TTL cache, safe for concurrent use. It has
// no size cap: memory grows with distinct requests within one TTL.
type MemoryCache struct {
	mu      sync.RWMutex
	entries map[string]memoryEntry
	closed  chan struct{}
}

// NewMemoryCache creates an empty cache and starts a janitor that drops
// expired entries once a minute.
func NewMemoryCache() *MemoryCache {
	c := &MemoryCache{entries: make(map[string]memoryEntry), closed: make(chan struct{})}
	go c.janitor()
	return c
}

func (c *MemoryCache) janitor() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-ticker.C:
			now := time.Now()
			c.mu.Lock()
			for k, e := range c.entries {
				if now.After(e.expires) {
					delete(c.entries, k)
				}
			}
			c.mu.Unlock()
		}
	}
}

// Close stops the janitor. Call it at most once: a second call panics.
func (c *MemoryCache) Close() {
	close(c.closed)
}

func (c *MemoryCache) Get(_ context.Context, key string) ([]byte, bool) {
	c.mu.RLock()
	e, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || time.Now().After(e.expires) {
		return nil, false
	}
	return e.value, true
}

func (c *MemoryCache) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	c.mu.Lock()
	c.entries[key] = memoryEntry{value: value, expires: time.Now().Add(ttl)}
	c.mu.Unlock()
	return nil
}
