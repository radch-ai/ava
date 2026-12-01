// Package catalog serves the plugins catalog: the embedded featured
// snapshot and a read-only proxy of the official MCP Registry, behind a
// bounded in-process TTL cache.
package catalog

import (
	"sync"
	"time"
)

// ttlCache is a bounded response cache keyed by request: fresh hits
// return without a registry round-trip, misses and expired entries
// refetch. Insertion order FIFO-caps the memory the request space
// can occupy.
type ttlCache struct {
	mu      sync.Mutex
	entries map[string]cacheEntry
	order   []string // insertion order, FIFO eviction
	max     int
}

type cacheEntry struct {
	value     any
	expiresAt time.Time
}

func newTTLCache(max int) *ttlCache {
	return &ttlCache{entries: make(map[string]cacheEntry), max: max}
}

// get returns the cached response only while it is still fresh; an
// expired entry is dropped and reported as a miss.
func (c *ttlCache) get(key string, now time.Time) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !entry.expiresAt.After(now) {
		delete(c.entries, key)
		c.dropFromOrder(key)
		return nil, false
	}
	return entry.value, true
}

// set stores a response, replacing an existing key in place; a new
// key evicts the oldest entries once the cache exceeds max.
func (c *ttlCache) set(key string, value any, ttl time.Duration, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; ok {
		c.entries[key] = cacheEntry{value: value, expiresAt: now.Add(ttl)}
		return
	}
	c.entries[key] = cacheEntry{value: value, expiresAt: now.Add(ttl)}
	c.order = append(c.order, key)
	for len(c.entries) > c.max {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
}

func (c *ttlCache) dropFromOrder(key string) {
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}
