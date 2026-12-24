package turns

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestOneAtATimeForAKeyAndNobodyElseWaits(t *testing.T) {
	var turns Turns
	unlock, err := turns.Lock(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if other, err := turns.Lock(context.Background(), "b"); err != nil {
		t.Fatal(err)
	} else {
		other()
	}
	soon, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := turns.Lock(soon, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a key that is held was given away: %v", err)
	}
	next := make(chan struct{})
	go func() {
		unlock, err := turns.Lock(context.Background(), "a")
		if err != nil {
			t.Error(err)
			return
		}
		unlock()
		close(next)
	}()
	select {
	case <-next:
		t.Fatal("two at once")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	select {
	case <-next:
	case <-time.After(5 * time.Second):
		t.Fatal("whoever waited never got its turn")
	}
}

func TestNoKeyStaysBehind(t *testing.T) {
	var turns Turns
	var wg sync.WaitGroup
	inside, most := 0, 0
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := turns.Lock(context.Background(), "a")
			if err != nil {
				t.Error(err)
				return
			}
			inside++
			most = max(most, inside)
			inside--
			unlock()
		}()
	}
	wg.Wait()
	if most != 1 || len(turns.keys) != 0 {
		t.Fatalf("%d at once, %d keys left", most, len(turns.keys))
	}
}
