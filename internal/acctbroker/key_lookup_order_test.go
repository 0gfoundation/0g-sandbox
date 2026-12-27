package acctbroker

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// heldLookups holds every lookup until the test lets one go, so that the order in which a pass begins them can be read.
type heldLookups struct {
	mu    sync.Mutex
	begun []string
	came  chan struct{}
	free  chan struct{}
}

func holdLookups(c *n3Client) *heldLookups {
	h := &heldLookups{came: make(chan struct{}, 100), free: make(chan struct{})}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookupKeyOut = func(address string) (Key, error) {
		h.mu.Lock()
		h.begun = append(h.begun, strings.TrimLeft(strings.TrimPrefix(address, "0x"), "0"))
		h.mu.Unlock()
		h.came <- struct{}{}
		<-h.free
		return n3GoodKey(address), nil
	}
	return h
}

func (h *heldLookups) wait(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-h.came:
		case <-time.After(10 * time.Second * raceSlowdown):
			t.Fatal("no further lookup begins")
		}
	}
}

func (h *heldLookups) order() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.begun)
}

// lookupOrderFixture has thirteen keys. The first ten are marked: the higher the number, the longer ago it was tried,
// but for 10, which was only ever read, and 5, whose stored read is newer than its try. Of the other three 13 was
// never tried since its read, 12 was tried before 11.
func lookupOrderFixture(t *testing.T) (br *Broker, client *n3Client, clock *clockBox, want []string) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	now := int64(1800010000)
	n3SeedPayers(t, store, 14, now-4000)
	client, clock = n3ClientFor(0), &clockBox{t: time.Unix(now, 0)}
	br = n2Broker(store, client, clock)
	put := func(i int, readAt, markedAt, triedAt int64) {
		key := fmt.Sprintf("key-%05d", i)
		if _, err := store.db.Exec(`UPDATE key_states SET refreshed_at=?1, written_at=?1, marked_at=?2 WHERE key_id=?3`, readAt, markedAt, key); err != nil {
			t.Fatal(err)
		}
		if triedAt != 0 {
			br.refreshBackoff.record(key, true, "down", time.Unix(triedAt, 0))
		}
	}
	if _, err := store.db.Exec(`DELETE FROM orders WHERE id='ord-00000'`); err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 9; i++ {
		put(int(i), now-3600+i, now-10, now-60*(i+1))
	}
	put(5, now-30, now-10, 0)
	put(10, now-3590, now-10, 0)
	put(11, now-3500, 0, now-120)
	put(12, now-3400, 0, now-180)
	put(13, now-3300, 0, 0)
	return br, client, clock, []string{"10", "9", "8", "7", "6", "4", "3", "2", "1", "5", "13", "12", "11"}
}

func inOrder(t *testing.T, got, want []string) {
	t.Helper()
	at := min(refreshMaxConcurrency, len(want))
	if len(got) != len(want) {
		t.Fatalf("looked up %v, want %v", got, want)
	}
	together := slices.Sorted(slices.Values(got[:at]))
	if !slices.Equal(together, slices.Sorted(slices.Values(want[:at]))) || !slices.Equal(got[at:], want[at:]) {
		t.Fatalf("looked up in the order %v, want %v (the first %d together)", got, want, at)
	}
}

func TestAPassBeginsWithTheKeysThatWaitedLongest(t *testing.T) {
	br, client, _, want := lookupOrderFixture(t)
	held := holdLookups(client)
	ended := beginPass(context.Background(), br)
	held.wait(t, refreshMaxConcurrency)
	for range len(want) - refreshMaxConcurrency {
		held.free <- struct{}{}
		held.wait(t, 1)
	}
	close(held.free)
	ended(t)
	inOrder(t, held.order(), want)
}

func TestThePassAfterOneThatWasCutShortGoesOnWhereThatEnded(t *testing.T) {
	br, client, clock, want := lookupOrderFixture(t)
	held := holdLookups(client)
	ctx, cancel := context.WithCancel(context.Background())
	ended := beginPass(ctx, br)
	held.wait(t, refreshMaxConcurrency)
	for range 3 {
		held.free <- struct{}{}
		held.wait(t, 1)
	}
	cancel()
	close(held.free)
	ended(t)
	read, left := 0, []string{}
	for _, id := range want {
		state, ok, err := br.Store.StoredKeyState(context.Background(), fmt.Sprintf("key-%05s", id))
		if err != nil || !ok {
			t.Fatalf("the state of key %s: found=%v %v", id, ok, err)
		}
		if state.BegunAt == clock.Now().Unix() {
			read++
			continue
		}
		left = append(left, id)
	}
	if read != 3 {
		t.Fatalf("%d keys are read by the pass that was cut short, want the three that were answered in time", read)
	}
	clock.advance(time.Minute)
	held = holdLookups(client)
	ended = beginPass(context.Background(), br)
	held.wait(t, refreshMaxConcurrency)
	for range len(left) - refreshMaxConcurrency {
		held.free <- struct{}{}
		held.wait(t, 1)
	}
	close(held.free)
	ended(t)
	inOrder(t, held.order(), left)
}

func TestLastActivityTakesTheNewerOfTheTryAndTheStoredRead(t *testing.T) {
	rb := &refreshBackoff{}
	now := time.Unix(1800000000, 0)
	rb.record("key-1", true, "down", now.Add(-time.Minute))
	if got := rb.lastActivity("key-1", now.Add(-time.Hour).Unix()); !got.Equal(now.Add(-time.Minute)) {
		t.Fatalf("lastActivity = %v, want the later try", got)
	}
	if got := rb.lastActivity("key-1", 0); !got.Equal(now.Add(-time.Minute)) {
		t.Fatalf("lastActivity = %v, want the try when nothing was stored", got)
	}
	if got := rb.lastActivity("key-2", now.Add(-2*time.Minute).Unix()); !got.Equal(now.Add(-2 * time.Minute)) {
		t.Fatalf("lastActivity = %v, want the stored read of a key never tried", got)
	}
}
