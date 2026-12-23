package registry

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// DigestCache answers the digests of many images for a public route. K is what
// one digest is read for; Fetch reads it, and gives an empty one without an error
// when there is none to have.
//
// A read belongs to the cache, not to the request that started it: one runs per
// K, MaxInflight together, and a caller who hangs up changes nothing for the
// others. A digest stands for TTL. When it cannot be read again the last good one
// is given until it is KeepFor old, unless the registry says that the image is
// gone; the next try comes after FailTTL. A K that is not asked for again is
// dropped, so the cache holds no more than what exists.
type DigestCache[K comparable] struct {
	Fetch          func(ctx context.Context, what K) (string, error)
	TTL            time.Duration
	FailTTL        time.Duration
	KeepFor        time.Duration
	PerReadTimeout time.Duration
	MaxWait        time.Duration
	MaxInflight    int
	Now            func() time.Time

	mu     sync.Mutex
	images map[K]*imageDigest
	places chan struct{}
}

type imageDigest struct {
	digest  string
	readAt  time.Time
	triedAt time.Time
	failed  bool
	reading chan struct{}
}

func NewDigestCache[K comparable](fetch func(ctx context.Context, what K) (string, error)) *DigestCache[K] {
	return &DigestCache[K]{
		Fetch:          fetch,
		TTL:            10 * time.Minute,
		FailTTL:        30 * time.Second,
		KeepFor:        time.Hour,
		PerReadTimeout: 10 * time.Second,
		MaxWait:        5 * time.Second,
		MaxInflight:    4,
		Now:            time.Now,
	}
}

// Hashes gives the digest of each, empty when there is none to give, after
// MaxWait at the latest.
func (c *DigestCache[K]) Hashes(ctx context.Context, asked []K) map[K]string {
	if c.MaxWait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.MaxWait)
		defer cancel()
	}
	for _, read := range c.startReads(asked) {
		select {
		case <-read:
		case <-ctx.Done():
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	digests := make(map[K]string, len(asked))
	for _, what := range asked {
		if img := c.images[what]; img != nil && c.Now().Sub(img.readAt) < c.KeepFor {
			digests[what] = img.digest
		} else {
			digests[what] = ""
		}
	}
	return digests
}

func (c *DigestCache[K]) startReads(asked []K) []chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.images == nil {
		c.images = map[K]*imageDigest{}
		c.places = make(chan struct{}, max(1, c.MaxInflight))
	}
	var reads []chan struct{}
	seen := make(map[K]bool, len(asked))
	for _, what := range asked {
		if seen[what] {
			continue
		}
		seen[what] = true
		img := c.images[what]
		if img == nil {
			img = &imageDigest{}
			c.images[what] = img
		}
		if img.reading == nil && c.due(img) {
			img.reading = make(chan struct{})
			go c.read(what, img)
		}
		if img.reading != nil {
			reads = append(reads, img.reading)
		}
	}
	for what, img := range c.images {
		if !seen[what] && img.reading == nil {
			delete(c.images, what)
		}
	}
	return reads
}

func (c *DigestCache[K]) due(img *imageDigest) bool {
	if img.triedAt.IsZero() {
		return true
	}
	stands := c.TTL
	if img.failed {
		stands = c.FailTTL
	}
	return c.Now().Sub(img.triedAt) >= stands
}

func (c *DigestCache[K]) read(what K, img *imageDigest) {
	c.places <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	if c.PerReadTimeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), c.PerReadTimeout)
	}
	digest, err := c.Fetch(ctx, what)
	cancel()
	<-c.places

	c.mu.Lock()
	defer c.mu.Unlock()
	img.triedAt = c.Now()
	img.failed = err != nil
	if err == nil {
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
