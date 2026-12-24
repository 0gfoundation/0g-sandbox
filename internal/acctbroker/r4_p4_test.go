package acctbroker

import (
	"context"
	"sync"
	"testing"
	"time"
)

func r4P4Fixture(t *testing.T) *usageFixture {
	t.Helper()
	f := newUsageFixture(t)
	f.br.MaxItemAge = 21600
	if _, err := f.store.db.Exec(`UPDATE listings SET first_listed_at=? WHERE app_id='prov-1'`, 1799990000); err != nil {
		t.Fatal(err)
	}
	return f
}

func r4P4BilledRunWindow(t *testing.T, b *Broker, windowStart int64) []AccountItem {
	t.Helper()
	return r4P1WindowReport(t, b, windowStart)
}

func r4P4RunTotal(items []AccountItem) (windows, micros int64) {
	for _, it := range items {
		if it.SKU == "sandbox.cpu" {
			windows++
			micros += it.AmountMicros
		}
	}
	return windows, micros
}

func r4P4StopFrom(t *testing.T, f *usageFixture, now int64) {
	t.Helper()
	stop := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "over_budget", RefreshedAt: now}
	if err := f.store.SetTripleVerdict(context.Background(), stop); err != nil {
		t.Fatal(err)
	}
}

// r4P4Told: two good minutes, the money ends, and the provider is told so with
// the answer to the next one. An hour later it is p.
func r4P4Told(t *testing.T, f *usageFixture, p int64) {
	t.Helper()
	f.br.Now = func() time.Time { return time.Unix(p-3600, 0) }
	for _, pre := range []int64{p - 3780, p - 3720} {
		r4P4BilledRunWindow(t, f.br, pre)
	}
	r4P4StopFrom(t, f, p-3600)
	if w, _ := r4P4RunTotal(r4P4BilledRunWindow(t, f.br, p-3660)); w != 1 {
		t.Fatalf("the minute with whose answer it was told: %d billed", w)
	}
	f.br.Now = func() time.Time { return time.Unix(p, 0) }
}

func TestR4SixtyParallelReportsAfterAStopBillFiveRunWindows(t *testing.T) {
	f := r4P4Fixture(t)
	p := int64(1800000000)
	r4P4Told(t, f, p)
	var mu sync.Mutex
	windows, micros := int64(0), int64(0)
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			items := r4P1WindowReport(t, f.br, p-3600+60*int64(i))
			w, m := r4P4RunTotal(items)
			if w > 0 {
				mu.Lock()
				windows += w
				micros += m
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if windows != 5 {
		t.Fatalf("60 parallel reports after a stop billed %d windows of run time, want 5", windows)
	}
	if micros == 0 {
		t.Fatal("no run time billed at all")
	}
}

func TestR4OutOfOrderArrivalBillsPerWindowLikeTheSequentialRun(t *testing.T) {
	run := func(t *testing.T, order []int) []int64 {
		t.Helper()
		f := r4P4Fixture(t)
		p := int64(1800000000)
		r4P4Told(t, f, p)
		perWindow := []int64{}
		for _, i := range order {
			items := r4P1WindowReport(t, f.br, p-3600+60*int64(i))
			amount := int64(0)
			for _, it := range items {
				if it.SKU == "sandbox.cpu" {
					amount += it.AmountMicros
				}
			}
			perWindow = append(perWindow, amount)
		}
		return perWindow
	}
	sequential := []int{}
	for i := 0; i < 60; i++ {
		sequential = append(sequential, i)
	}
	shuffled := make([]int, 0, 60)
	for i := 59; i >= 0; i-- {
		shuffled = append(shuffled, i)
	}
	even := []int{}
	odd := []int{}
	for i := 0; i < 60; i += 2 {
		even = append(even, i)
		odd = append(odd, i+1)
	}
	shuffled2 := append(append([]int{}, even...), odd...)
	seq := run(t, sequential)
	billed := int64(0)
	for _, amount := range seq {
		if amount > 0 {
			billed++
		}
	}
	if billed != 5 {
		t.Fatalf("sequential windows billed in full = %d, want 5", billed)
	}
	for name, order := range map[string][]int{"reversed": shuffled, "even-then-odd": shuffled2} {
		got := run(t, order)
		if len(got) != len(seq) {
			t.Fatalf("%s arrival produced %d window answers, want %d", name, len(got), len(seq))
		}
		for i := range seq {
			if (seq[i] > 0) != (got[i] > 0) {
				t.Fatalf("%s arrival billed window %d at %d micros; the sequential run billed it at %d micros: per-window amounts must match", name, i, got[i], seq[i])
			}
		}
	}
}
