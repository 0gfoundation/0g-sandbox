package registry

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func countingCache(fetch func(ctx context.Context, ref string) (string, error)) (*DigestCache, *atomic.Int64) {
	var calls atomic.Int64
	c := NewDigestCache()
	c.Fetch = func(ctx context.Context, ref string) (string, error) {
		calls.Add(1)
		return fetch(ctx, ref)
	}
	return c, &calls
}

func refs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("localhost/img-%d:1", i)
	}
	return out
}

func TestDigestCacheColdWarmAndOneReadPerRef(t *testing.T) {
	all := refs(40)
	c, calls := countingCache(func(context.Context, string) (string, error) {
		return "sha256:" + fmt.Sprintf("%064d", time.Now().UnixNano()), nil
	})
	ctx := context.Background()
	got := c.Hashes(ctx, all)
	if len(got) != 40 {
		t.Fatalf("40 answers, got %d", len(got))
	}
	if calls.Load() != 40 {
		t.Errorf("one fetch per ref, got %d", calls.Load())
	}
	before := calls.Load()
	warm := c.Hashes(ctx, all)
	if warm["localhost/img-0:1"] != got["localhost/img-0:1"] {
		t.Error("the digest must not change while cached")
	}
	if calls.Load() != before {
		t.Errorf("a call within the ttl must not read the registry, %d new reads", calls.Load()-before)
	}
}

func TestDigestCacheFiftyConcurrentRequestsReadOncePerRef(t *testing.T) {
	all := refs(40)
	c, calls := countingCache(func(context.Context, string) (string, error) {
		return "sha256:" + fmt.Sprintf("%064d", 1), nil
	})
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Hashes(context.Background(), all)
		}()
	}
	wg.Wait()
	if calls.Load() != 40 {
		t.Errorf("50 requests at once must read the registry once per ref, got %d fetches", calls.Load())
	}
}

func TestDigestCacheHangingRegistryAnswersWithinItsBudget(t *testing.T) {
	all := refs(40)
	c, calls := countingCache(func(ctx context.Context, ref string) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
			return "sha256:x", nil
		}
	})
	c.PerReadTimeout = 50 * time.Millisecond
	c.MaxWait = 400 * time.Millisecond
	start := time.Now()
	got := c.Hashes(context.Background(), all)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("40 snapshots must answer within the 5 s budget, took %v", elapsed)
	}
	for ref, h := range got {
		if h != "" {
			t.Errorf("ref %s answered %q from a hanging registry", ref, h)
		}
	}
	if calls.Load() > 40 {
		t.Errorf("at most one fetch per ref, got %d", calls.Load())
	}
}

func TestDigestCacheLimitsConcurrentReads(t *testing.T) {
	all := refs(12)
	var inflight atomic.Int64
	var peak atomic.Int64
	c, _ := countingCache(func(ctx context.Context, ref string) (string, error) {
		cur := inflight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		defer inflight.Add(-1)
		time.Sleep(20 * time.Millisecond)
		return "sha256:y", nil
	})
	c.Hashes(context.Background(), all)
	if peak.Load() > 4 {
		t.Errorf("at most 4 registry reads at once, saw %d", peak.Load())
	}
}

func TestDigestCacheOneUnknownImageKeepsTheOthers(t *testing.T) {
	all := []string{"localhost/known-1:1", "localhost/missing:1", "localhost/known-2:1"}
	c, _ := countingCache(func(_ context.Context, ref string) (string, error) {
		if ref == "localhost/missing:1" {
			return "", fmt.Errorf("not found")
		}
		return "sha256:" + ref, nil
	})
	got := c.Hashes(context.Background(), all)
	if got["localhost/known-1:1"] != "sha256:localhost/known-1:1" || got["localhost/known-2:1"] != "sha256:localhost/known-2:1" {
		t.Errorf("the others must be there, got %v", got)
	}
	if got["localhost/missing:1"] != "" {
		t.Errorf("an unknown image must be empty, got %q", got["localhost/missing:1"])
	}
}

func TestDigestCacheFailureIsHeldThenRetried(t *testing.T) {
	c, calls := countingCache(func(_ context.Context, ref string) (string, error) {
		return "", fmt.Errorf("boom")
	})
	c.FailTTL = 60 * time.Millisecond
	c.Now = func() time.Time { return time.Now() }
	ref := "localhost/flaky:1"
	if got := c.Hashes(context.Background(), []string{ref})[ref]; got != "" {
		t.Fatalf("a failing read is empty, got %q", got)
	}
	held := calls.Load()
	if got := c.Hashes(context.Background(), []string{ref})[ref]; got != "" {
		t.Fatalf("still empty while the failure is held, got %q", got)
	}
	if calls.Load() != held {
		t.Errorf("a failure is held for its own ttl, %d extra fetches", calls.Load()-held)
	}
	time.Sleep(80 * time.Millisecond)
	c.Fetch = func(context.Context, string) (string, error) { return "sha256:recovered", nil }
	if got := c.Hashes(context.Background(), []string{ref}); got["localhost/flaky:1"] != "sha256:recovered" {
		t.Fatalf("the failure must be retried after its ttl, got %v", got)
	}
}

func TestDigestCacheDropsDigestsOfGoneSnapshots(t *testing.T) {
	c, calls := countingCache(func(_ context.Context, ref string) (string, error) {
		return "sha256:" + ref, nil
	})
	c.Hashes(context.Background(), []string{"localhost/stays:1", "localhost/goes:1"})
	c.Hashes(context.Background(), []string{"localhost/stays:1"})
	after := calls.Load()
	third := c.Hashes(context.Background(), []string{"localhost/stays:1", "localhost/goes:1"})
	if calls.Load() != after+1 {
		t.Errorf("a pruned digest must be fetched again, %d extra fetches", calls.Load()-after)
	}
	if third["localhost/goes:1"] == "" {
		t.Error("the returned digest of a refetched snapshot must be there")
	}
}

func TestDigestCacheFollowsARespointedImageAfterItsTtl(t *testing.T) {
	var digest atomic.Value
	digest.Store("sha256:first")
	ref := "localhost/again:1"
	c, calls := countingCache(func(context.Context, string) (string, error) {
		return digest.Load().(string), nil
	})
	c.TTL = 60 * time.Millisecond
	c.Now = time.Now
	if got := c.Hashes(context.Background(), []string{ref})[ref]; got != "sha256:first" {
		t.Fatalf("first digest, got %q", got)
	}
	digest.Store("sha256:second")
	if got := c.Hashes(context.Background(), []string{ref})[ref]; got != "sha256:first" {
		t.Fatalf("within the ttl the old digest stands, got %q", got)
	}
	time.Sleep(80 * time.Millisecond)
	if got := c.Hashes(context.Background(), []string{ref}); got["localhost/again:1"] != "sha256:second" {
		t.Fatalf("after the ttl the new image must be read, got %v", got)
	}
	if calls.Load() < 2 || calls.Load() > 3 {
		t.Errorf("the refetched digest must come from the registry, %d fetches", calls.Load())
	}
}
