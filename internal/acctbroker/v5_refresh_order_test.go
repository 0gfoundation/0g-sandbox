package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type v5LookupAccounts struct {
	mu        sync.Mutex
	waves     [][]string
	waveOpen  bool
	completed int
	wait      time.Duration
	waitBy    map[string]time.Duration
}

func (a *v5LookupAccounts) LookupKey(ctx context.Context, address string) (Key, error) {
	id := strings.TrimPrefix(address, "0x")
	a.mu.Lock()
	if !a.waveOpen {
		a.waves = append(a.waves, []string{id})
		a.waveOpen = true
	} else {
		a.waves[len(a.waves)-1] = append(a.waves[len(a.waves)-1], id)
	}
	a.mu.Unlock()
	wait := a.wait
	if a.waitBy != nil {
		if w, ok := a.waitBy[id]; ok {
			wait = w
		}
	}
	select {
	case <-time.After(wait):
	case <-ctx.Done():
	}
	a.mu.Lock()
	a.completed++
	a.waveOpen = false
	a.mu.Unlock()
	if ctx.Err() != nil {
		return Key{}, ctx.Err()
	}
	return Key{AccountID: "acc-" + id, PrincipalID: "pr-" + id, KeyID: id, Products: []string{"sandbox"}, Cursor: 1}, nil
}

func (a *v5LookupAccounts) Verdict(context.Context, string, string, string) (Verdict, error) {
	return Verdict{}, nil
}

func (a *v5LookupAccounts) Verdicts(ctx context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, e)
}

func (a *v5LookupAccounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	out := []ItemOutcome{}
	for _, it := range items {
		out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return out, nil, nil
}

func (a *v5LookupAccounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *v5LookupAccounts) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

// v5Payers is in the worst order the pass can get: the newest of each kind
// first, the marked ones between the others.
func v5Payers(wall *clockBox) []payer {
	base := wall.Now().Unix()
	out := []payer{}
	for i := 5; i >= 0; i-- {
		out = append(out, payer{account: fmt.Sprintf("acc-due-%d", i), principal: fmt.Sprintf("pr-due-%d", i),
			key: fmt.Sprintf("due-%d", i), address: fmt.Sprintf("0xdue-%d", i), keyAt: base - int64(i+1)*1000})
		if i%2 == 0 {
			out = append(out, payer{account: fmt.Sprintf("acc-marked-%d", i), principal: fmt.Sprintf("pr-marked-%d", i),
				key: fmt.Sprintf("marked-%d", i), address: fmt.Sprintf("0xmarked-%d", i), markedAt: base - 100})
		}
	}
	return out
}

// v5Want is the order the contract wants: the marked keys first, then the
// others, in each group the one tried or looked up longest ago first. The
// marked ones were tried 600, 400 and 200 seconds ago, the others were read
// 6000 down to 1000 seconds ago.
func v5Want() []string {
	return []string{"marked-0", "marked-2", "marked-4", "due-5", "due-4", "due-3", "due-2", "due-1", "due-0"}
}

func TestV5ThePassLooksUpTheMarkedKeysFirstAndTheOldestTriedLongestAgo(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	client := &v5LookupAccounts{wait: 15 * time.Millisecond}
	f.br.Accounts = client
	base := wall.Now().Unix()
	for i := range 6 {
		f.br.refreshBackoff.record(fmt.Sprintf("marked-%d", i), false, "", time.Unix(base-int64(6-i)*100, 0))
	}
	f.br.refreshKeys(context.Background(), v5Payers(wall), wall.Now())
	client.mu.Lock()
	waves := client.waves
	client.mu.Unlock()
	want := v5Want()
	if len(waves) < 2 {
		t.Fatalf("the pass made %d waves of lookups, want the eight slots of the pass filled and then the rest", len(waves))
	}
	firstWave := map[string]bool{}
	for _, id := range waves[0] {
		firstWave[id] = true
	}
	for _, id := range want[:8] {
		if !firstWave[id] {
			t.Fatalf("the first wave of lookups was %v, want the eight the contract names first (starting with %s)", waves[0], want[0])
		}
	}
	if len(waves[0]) != 8 {
		t.Fatalf("the first wave held %d lookups, want the pass's eight slots", len(waves[0]))
	}
	rest := map[string]bool{}
	for _, w := range waves[1:] {
		for _, id := range w {
			rest[id] = true
		}
	}
	for _, id := range want[8:] {
		if !rest[id] {
			t.Fatalf("the lookups after the first wave were %v, want the four youngest of the pass's order", waves[1:])
		}
	}
}

func TestV5APassThatEndsInTheMiddleHasLookedUpTheOldestFirst(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	client := &v5LookupAccounts{wait: time.Millisecond, waitBy: map[string]time.Duration{"due-0": 700 * time.Millisecond}}
	f.br.Accounts = client
	base := wall.Now().Unix()
	for i := range 6 {
		f.br.refreshBackoff.record(fmt.Sprintf("marked-%d", i), false, "", time.Unix(base-int64(6-i)*100, 0))
	}
	payers := v5Payers(wall)
	ninth := v5Want()[8]
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	f.br.refreshKeys(ctx, payers, wall.Now())
	client.mu.Lock()
	waves := client.waves
	client.mu.Unlock()
	_ = waves
	if len(waves) < 2 {
		t.Fatalf("the pass that ran out of time made %d waves, want a ninth lookup behind the eight slots", len(waves))
	}
	lastWave := waves[len(waves)-1]
	if len(lastWave) != 1 || lastWave[0] != ninth {
		t.Fatalf("the lookup that began after the pass had no time left was %v, want %s, the youngest of the pass's order", lastWave, ninth)
	}
	read, readOK, err := f.store.StoredKeyState(context.Background(), v5Want()[0])
	if err != nil || !readOK || !read.Usable {
		t.Fatalf("the oldest marked key was not read while the pass had time: %+v found=%v %v", read, readOK, err)
	}
	late, lateOK, err := f.store.StoredKeyState(context.Background(), ninth)
	if err != nil {
		t.Fatal(err)
	}
	if lateOK {
		t.Fatalf("the lookup that began after the pass had ended was read anyway: %+v", late)
	}
}

func TestV5LastActivityTakesTheNewerOfTheTryAndTheStoredRead(t *testing.T) {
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
