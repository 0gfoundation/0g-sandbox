package acctbroker

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestStopWithinAnswerLimitPassesTheProviderAnswer(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	sbx, _ := stopTestCreate(t, f)
	old := stopAnswerLimit
	stopAnswerLimit = 400 * time.Millisecond
	defer func() { stopAnswerLimit = old }()
	gate := make(chan struct{})
	f.prov1.actionGate.Store(gate)
	time.AfterFunc(150*time.Millisecond, func() { close(gate) })
	code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["id"] != sbx {
		t.Fatalf("stop answer = %s", body)
	}
}

func TestThirtyStopsAtOnceMakeOneProviderCall(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	sbx, _ := stopTestCreate(t, f)
	old := stopAnswerLimit
	stopAnswerLimit = 60 * time.Millisecond
	defer func() { stopAnswerLimit = old }()
	gate := make(chan struct{})
	f.prov1.actionGate.Store(gate)
	time.AfterFunc(400*time.Millisecond, func() { close(gate) })
	codes := make([]int, 30)
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
			codes[i] = code
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stops did not come back at once")
	}
	for i, code := range codes {
		if code != http.StatusAccepted {
			t.Fatalf("stop %d answered %d", i, code)
		}
	}
	if got := f.prov1.stops.Load(); got != 1 {
		t.Fatalf("the provider was asked %d times", got)
	}
}

