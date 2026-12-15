package sub

import (
	"container/list"
	"sync"
	"time"
)

const (
	defaultSubscriptionCacheTTL      = 15 * time.Second
	defaultSubscriptionCacheMaxBytes = 16 << 20
	defaultSubscriptionCacheMaxEntry = 4 << 20
)

// subscriptionRenderCache is a bounded, TTL-limited process cache for rendered
// subscription bodies. Callers must validate authorization and load the fresh
// dependency snapshot before computing a key; the key covers the authorized
// scope, format, settings and every rendered dependency, so a stale entry can
// never bypass an authorization check or hide a database change. The TTL only
// bounds content fetched from external subscription URLs, which has no version
// signal in this process.
type subscriptionRenderCache struct {
	mu            sync.Mutex
	maxBytes      int
	maxEntryBytes int
	ttl           time.Duration
	totalBytes    int
	order         *list.List
	entries       map[string]*list.Element

	hits      int64
	misses    int64
	evictions int64
	skipped   int64
	renders   int64

	inflightMu sync.Mutex
	inflight   map[string]*subscriptionInflight
}

type subscriptionCacheEntry struct {
	key     string
	body    string
	headers []string
	size    int
	expires time.Time
	element *list.Element
}

type subscriptionCacheStats struct {
	Entries   int
	Bytes     int
	Hits      int64
	Misses    int64
	Evictions int64
	Skipped   int64
	Renders   int64
}

type subscriptionInflight struct {
	done    chan struct{}
	body    string
	headers []string
	err     error
}

func newSubscriptionRenderCache(maxBytes, maxEntryBytes int, ttl time.Duration) *subscriptionRenderCache {
	return &subscriptionRenderCache{
		maxBytes:      maxBytes,
		maxEntryBytes: maxEntryBytes,
		ttl:           ttl,
		order:         list.New(),
		entries:       map[string]*list.Element{},
		inflight:      map[string]*subscriptionInflight{},
	}
}

var subscriptionCache = newSubscriptionRenderCache(
	defaultSubscriptionCacheMaxBytes,
	defaultSubscriptionCacheMaxEntry,
	defaultSubscriptionCacheTTL,
)

func (c *subscriptionRenderCache) configure(maxBytes, maxEntryBytes int, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxBytes = maxBytes
	c.maxEntryBytes = maxEntryBytes
	c.ttl = ttl
	c.order = list.New()
	c.entries = map[string]*list.Element{}
	c.totalBytes = 0
	c.hits, c.misses, c.evictions, c.skipped, c.renders = 0, 0, 0, 0, 0
}

func (c *subscriptionRenderCache) clear() {
	c.configure(c.maxBytes, c.maxEntryBytes, c.ttl)
}

func (c *subscriptionRenderCache) stats() subscriptionCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return subscriptionCacheStats{
		Entries: len(c.entries), Bytes: c.totalBytes,
		Hits: c.hits, Misses: c.misses, Evictions: c.evictions,
		Skipped: c.skipped, Renders: c.renders,
	}
}

func (c *subscriptionRenderCache) removeElementLocked(el *list.Element) {
	entry, _ := el.Value.(*subscriptionCacheEntry)
	if entry == nil {
		c.order.Remove(el)
		return
	}
	c.totalBytes -= entry.size
	delete(c.entries, entry.key)
	c.order.Remove(el)
}

func (c *subscriptionRenderCache) pruneExpiredLocked(now time.Time) {
	for el := c.order.Back(); el != nil; {
		prev := el.Prev()
		entry, _ := el.Value.(*subscriptionCacheEntry)
		if entry != nil && !entry.expires.After(now) {
			c.removeElementLocked(el)
		}
		el = prev
	}
}

func (c *subscriptionRenderCache) get(key string) (string, []string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		c.misses++
		return "", nil, false
	}
	entry, _ := el.Value.(*subscriptionCacheEntry)
	if entry == nil || !entry.expires.After(time.Now()) {
		if entry != nil {
			c.removeElementLocked(el)
		} else {
			c.order.Remove(el)
			delete(c.entries, key)
		}
		c.misses++
		return "", nil, false
	}
	c.order.MoveToFront(el)
	c.hits++
	return entry.body, append([]string(nil), entry.headers...), true
}

func (c *subscriptionRenderCache) put(key, body string, headers []string) {
	size := len(body) + len(key)
	for _, header := range headers {
		size += len(header)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if size > c.maxEntryBytes || size > c.maxBytes {
		c.skipped++
		return
	}
	if el, ok := c.entries[key]; ok {
		c.removeElementLocked(el)
	}
	now := time.Now()
	c.pruneExpiredLocked(now)
	for c.totalBytes+size > c.maxBytes {
		oldest := c.order.Back()
		if oldest == nil {
			c.skipped++
			return
		}
		c.evictions++
		c.removeElementLocked(oldest)
	}
	entry := &subscriptionCacheEntry{
		key: key, body: body, headers: append([]string(nil), headers...),
		size: size, expires: now.Add(c.ttl),
	}
	c.entries[key] = c.order.PushFront(entry)
	c.totalBytes += size
}

// getOrRender coalesces concurrent identical renders (singleflight). The
// caller has already authenticated and built the fresh dependency snapshot.
func (c *subscriptionRenderCache) getOrRender(key string, render func() (*string, []string, error)) (*string, []string, error) {
	if body, headers, ok := c.get(key); ok {
		result := body
		return &result, headers, nil
	}
	c.inflightMu.Lock()
	if call, ok := c.inflight[key]; ok {
		c.inflightMu.Unlock()
		<-call.done
		if call.err != nil {
			return nil, nil, call.err
		}
		result := call.body
		return &result, append([]string(nil), call.headers...), nil
	}
	call := &subscriptionInflight{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Lock()
	c.renders++
	c.mu.Unlock()
	c.inflightMu.Unlock()

	body, headers, err := render()
	call.err = err
	if err == nil && body != nil {
		call.body = *body
		call.headers = append([]string(nil), headers...)
		c.put(key, call.body, call.headers)
	}
	close(call.done)
	c.inflightMu.Lock()
	delete(c.inflight, key)
	c.inflightMu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	if body == nil {
		return nil, headers, nil
	}
	result := *body
	return &result, headers, nil
}

func clearSubscriptionCacheForTest() {
	subscriptionCache.configure(
		defaultSubscriptionCacheMaxBytes,
		defaultSubscriptionCacheMaxEntry,
		defaultSubscriptionCacheTTL,
	)
}
