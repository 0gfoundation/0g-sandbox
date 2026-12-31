package registry

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

func TestACallerWhoLeavesDoesNotEmptyTheListForOthers(t *testing.T) {
	started := make(chan struct{})
	c, calls := countingCache(func(ctx context.Context, _ string) (string, error) {
		close(started)
		select {
		case <-time.After(50 * time.Millisecond):
			return "sha256:good", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	impatient, leave := context.WithCancel(context.Background())
	go func() { <-started; leave() }()
	c.Hashes(impatient, []string{"img"})
	if got := c.Hashes(context.Background(), []string{"img"})["img"]; got != "sha256:good" {
		t.Fatalf("the caller after the one who left gets %q", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("%d reads, the second caller should have waited for the first one's", calls.Load())
	}
}

func TestADigestOutlivesFailedReadsForAnHour(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	answer := func() (string, error) { return "sha256:good", nil }
	c, _ := countingCache(func(context.Context, string) (string, error) { return answer() })
	c.Now = func() time.Time { return now }
	at := func(after time.Duration) string {
		now = time.Unix(1_800_000_000, 0).Add(after)
		return c.Hashes(context.Background(), []string{"img"})["img"]
	}
	at(0)
	for _, failure := range []error{context.DeadlineExceeded, fmt.Errorf("wrapped: %w", &transport.Error{StatusCode: http.StatusBadGateway})} {
		answer = func() (string, error) { return "", failure }
		for _, minutes := range []time.Duration{11, 12, 59} {
			if got := at(minutes * time.Minute); got != "sha256:good" {
				t.Fatalf("%d min after the last good read, %v: %q", minutes, failure, got)
			}
		}
	}
	if got := at(60 * time.Minute); got != "" {
		t.Fatalf("an hour without a good read still gives %q", got)
	}
	answer = func() (string, error) { return "sha256:next", nil }
	if got := at(61 * time.Minute); got != "sha256:next" {
		t.Fatalf("the registry is back and the list says %q", got)
	}
}

func TestAnImageTheRegistryNoLongerHasLosesItsDigestAtOnce(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var failure error
	c, _ := countingCache(func(context.Context, string) (string, error) { return "sha256:good", failure })
	c.Now = func() time.Time { return now }
	c.Hashes(context.Background(), []string{"img"})
	now, failure = now.Add(11*time.Minute), fmt.Errorf("get digest: %w", &transport.Error{StatusCode: http.StatusNotFound})
	if got := c.Hashes(context.Background(), []string{"img"})["img"]; got != "" {
		t.Fatalf("a deleted image still has the digest %q", got)
	}
}

func TestManyCallersTogetherStayWithinTheLimitOfReads(t *testing.T) {
	var now, peak atomic.Int64
	c, calls := countingCache(func(context.Context, string) (string, error) {
		n := now.Add(1)
		defer now.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		time.Sleep(10 * time.Millisecond)
		return "sha256:y", nil
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			defer cancel()
			c.Hashes(ctx, refs(24))
		}()
	}
	wg.Wait()
	c.Hashes(context.Background(), refs(24))
	if peak.Load() > 4 || calls.Load() != 24 {
		t.Fatalf("%d reads at once, %d in all for 24 images", peak.Load(), calls.Load())
	}
}
