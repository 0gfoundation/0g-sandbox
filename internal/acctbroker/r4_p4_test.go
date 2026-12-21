package acctbroker

import (
	"context"
	"sync"
	"testing"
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

func TestR4SixtyParallelReportsAfterAStopBillFiveRunWindows(t *testing.T) {
	f := r4P4Fixture(t)
	p := int64(1800000000)
	now := f.br.Now().Unix()
	for _, pre := range []int64{now - 3720, now - 3660} {
		r4P4BilledRunWindow(t, f.br, pre)
	}
	r4P4StopFrom(t, f, f.br.Now().Unix())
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

func TestR4OutOfOrderArrivalGivesTheSameTotal(t *testing.T) {
	run := func(t *testing.T, order []int) (windows, micros int64) {
		t.Helper()
		f := r4P4Fixture(t)
		p := int64(1800000000)
		now := f.br.Now().Unix()
		for _, pre := range []int64{now - 3720, now - 3660} {
			r4P4BilledRunWindow(t, f.br, pre)
		}
		r4P4StopFrom(t, f, f.br.Now().Unix())
		for _, i := range order {
			items := r4P1WindowReport(t, f.br, p-3600+60*int64(i))
			w, m := r4P4RunTotal(items)
			if w > 0 {
				windows += w
				micros += m
			}
		}
		return windows, micros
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
	sw, smicros := run(t, sequential)
	if sw != 5 {
		t.Fatalf("sequential windows billed = %d, want 5", sw)
	}
	for name, order := range map[string][]int{"reversed": shuffled, "even-then-odd": shuffled2} {
		w, m := run(t, order)
		if w != sw || m != smicros {
			t.Fatalf("%s arrival billed %d windows %d micros; sequential = %d windows %d micros", name, w, m, sw, smicros)
		}
	}
}
