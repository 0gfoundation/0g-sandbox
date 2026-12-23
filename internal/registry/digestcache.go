package registry

import (
	"context"
	"sync"
	"time"
)

// DigestCache answers the digest of many image references with one registry
// read per reference, bounded in flight and in time: a public route may ask
// for every snapshot at once while the registry hangs. Good digests stand for
// the TTL, failures for their own shorter TTL, and a digest whose reference is
// not asked for again is dropped, so the cache holds no more than the
// snapshots that exist.
type DigestCache struct {
	Fetch          func(ctx context.Context, imageRef string) (string, error)
	TTL            time.Duration
	FailTTL        time.Duration
	PerReadTimeout time.Duration
	MaxWait        time.Duration
	MaxInflight    int
	Now            func() time.Time

	mu      sync.Mutex
	entries map[string]digestEntry
	flights map[string]*digestFlight
	sem     chan struct{}
}

type digestEntry struct {
	digest    string
	ok        bool
	fetchedAt time.Time
}

type digestFlight struct {
	ownerDone chan struct{}
	entry     digestEntry
}

func NewDigestCache() *DigestCache {
	return &DigestCache{
		Fetch:          GetDigest,
		TTL:            10 * time.Minute,
		FailTTL:        30 * time.Second,
		PerReadTimeout: 3 * time.Second,
		MaxWait:        5 * time.Second,
		MaxInflight:    4,
		Now:            time.Now,
	}
}

func (c *DigestCache) cachedLocked(ref string) (digestEntry, bool) {
	entry, ok := c.entries[ref]
	if !ok {
		return digestEntry{}, false
	}
	ttl := c.FailTTL
	if entry.ok {
		ttl = c.TTL
	}
	if c.Since(entry) >= ttl {
		return digestEntry{}, false
	}
	return entry, true
}

func (c *DigestCache) Since(entry digestEntry) time.Duration {
	return c.Now().Sub(entry.fetchedAt)
}

func (c *DigestCache) semaphore() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sem == nil {
		c.sem = make(chan struct{}, c.MaxInflight)
	}
	return c.sem
}

func (c *DigestCache) fetch(ctx context.Context, ref string) digestEntry {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]digestEntry{}
	}
	if c.flights == nil {
		c.flights = map[string]*digestFlight{}
	}
	if entry, ok := c.cachedLocked(ref); ok {
		c.mu.Unlock()
		return entry
	}
	if f, ok := c.flights[ref]; ok {
		c.mu.Unlock()
		select {
		case <-f.ownerDone:
			return f.entry
		case <-ctx.Done():
			return digestEntry{fetchedAt: c.Now()}
		}
	}
	f := &digestFlight{ownerDone: make(chan struct{})}
	c.flights[ref] = f
	c.mu.Unlock()

	entry := digestEntry{fetchedAt: c.Now()}
	if c.PerReadTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.PerReadTimeout)
		defer cancel()
	}
	if c.MaxInflight > 0 {
		select {
		case c.semaphore() <- struct{}{}:
			defer func() { <-c.semaphore() }()
		case <-ctx.Done():
			c.release(ref, f, entry, false)
			return entry
		}
	}
	digest, err := c.Fetch(ctx, ref)
	entry.fetchedAt = c.Now()
	if err == nil && digest != "" {
		entry.digest = digest
		entry.ok = true
	}
	c.release(ref, f, entry, true)
	return entry
}

func (c *DigestCache) release(ref string, f *digestFlight, entry digestEntry, store bool) {
	f.entry = entry
	close(f.ownerDone)
	c.mu.Lock()
	if store {
		c.entries[ref] = entry
	}
	if cur, ok := c.flights[ref]; ok && cur == f {
		delete(c.flights, ref)
	}
	c.mu.Unlock()
}

func (c *DigestCache) Hashes(ctx context.Context, refs []string) map[string]string {
	if c.MaxWait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.MaxWait)
		defer cancel()
	}
	result := make(map[string]string, len(refs))
	asked := make(map[string]bool, len(refs))
	needed := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref == "" || asked[ref] {
			continue
		}
		asked[ref] = true
		c.mu.Lock()
		entry, ok := c.cachedLocked(ref)
		c.mu.Unlock()
		if ok {
			result[ref] = entry.digest
			continue
		}
		needed = append(needed, ref)
	}
	c.mu.Lock()
	for ref := range c.entries {
		if !asked[ref] {
			delete(c.entries, ref)
		}
	}
	c.mu.Unlock()
	if len(needed) == 0 {
		return result
	}
	var wg sync.WaitGroup
	var out sync.Map
	workers := len(needed)
	if c.MaxInflight > 0 && c.MaxInflight < workers {
		workers = c.MaxInflight
	}
	queue := make(chan string)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ref := range queue {
				entry := c.fetch(ctx, ref)
				out.Store(ref, entry.digest)
			}
		}()
	}
	go func() {
		defer close(queue)
		for _, ref := range needed {
			select {
			case queue <- ref:
			case <-ctx.Done():
				return
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	for _, ref := range needed {
		if v, ok := out.Load(ref); ok {
			result[ref] = v.(string)
		} else {
			result[ref] = ""
		}
	}
	return result
}
