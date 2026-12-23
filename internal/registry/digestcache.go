package registry

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// DigestCache answers the digests of many image references for a public route.
//
// A read belongs to the cache, not to the request that started it: one runs per
// reference, MaxInflight together, and a caller who hangs up changes nothing for
// the others. A digest stands for TTL. When it cannot be read again the last good
// one is given until it is KeepFor old, unless the registry says that the image is
// gone; the next try comes after FailTTL. A reference that is not asked for again
// is dropped, so the cache holds no more than the snapshots that exist.
type DigestCache struct {
	Fetch          func(ctx context.Context, imageRef string) (string, error)
	TTL            time.Duration
	FailTTL        time.Duration
	KeepFor        time.Duration
	PerReadTimeout time.Duration
	MaxWait        time.Duration
	MaxInflight    int
	Now            func() time.Time

	mu     sync.Mutex
	images map[string]*imageDigest
	places chan struct{}
}

type imageDigest struct {
	digest  string
	readAt  time.Time
	triedAt time.Time
	failed  bool
	reading chan struct{}
}

func NewDigestCache() *DigestCache {
	return &DigestCache{
		Fetch:          GetDigest,
		TTL:            10 * time.Minute,
		FailTTL:        30 * time.Second,
		KeepFor:        time.Hour,
		PerReadTimeout: 3 * time.Second,
		MaxWait:        5 * time.Second,
		MaxInflight:    4,
		Now:            time.Now,
	}
}

// Hashes gives the digest of each reference, empty when there is none to give,
// after MaxWait at the latest.
func (c *DigestCache) Hashes(ctx context.Context, refs []string) map[string]string {
	if c.MaxWait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.MaxWait)
		defer cancel()
	}
	for _, read := range c.startReads(refs) {
		select {
		case <-read:
		case <-ctx.Done():
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	digests := make(map[string]string, len(refs))
	for _, ref := range refs {
		if img := c.images[ref]; img != nil && c.Now().Sub(img.readAt) < c.KeepFor {
			digests[ref] = img.digest
		} else {
			digests[ref] = ""
		}
	}
	return digests
}

func (c *DigestCache) startReads(refs []string) []chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.images == nil {
		c.images = map[string]*imageDigest{}
		c.places = make(chan struct{}, max(1, c.MaxInflight))
	}
	var reads []chan struct{}
	asked := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref == "" || asked[ref] {
			continue
		}
		asked[ref] = true
		img := c.images[ref]
		if img == nil {
			img = &imageDigest{}
			c.images[ref] = img
		}
		if img.reading == nil && c.due(img) {
			img.reading = make(chan struct{})
			go c.read(ref, img)
		}
		if img.reading != nil {
			reads = append(reads, img.reading)
		}
	}
	for ref, img := range c.images {
		if !asked[ref] && img.reading == nil {
			delete(c.images, ref)
		}
	}
	return reads
}

func (c *DigestCache) due(img *imageDigest) bool {
	if img.triedAt.IsZero() {
		return true
	}
	stands := c.TTL
	if img.failed {
		stands = c.FailTTL
	}
	return c.Now().Sub(img.triedAt) >= stands
}

func (c *DigestCache) read(ref string, img *imageDigest) {
	c.places <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	if c.PerReadTimeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), c.PerReadTimeout)
	}
	digest, err := c.Fetch(ctx, ref)
	cancel()
	<-c.places

	c.mu.Lock()
	defer c.mu.Unlock()
	img.triedAt = c.Now()
	img.failed = err != nil || digest == ""
	if !img.failed {
		img.digest, img.readAt = digest, img.triedAt
	} else if imageIsGone(err) {
		img.digest = ""
	}
	close(img.reading)
	img.reading = nil
}

func imageIsGone(err error) bool {
	var refused *transport.Error
	return errors.As(err, &refused) && refused.StatusCode == http.StatusNotFound
}
