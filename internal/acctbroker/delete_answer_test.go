package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestDeleteAnswers202WhileTheProviderTakesItsTime(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	sbx, _ := stopTestCreate(t, f)
	old := stopAnswerLimit
	stopAnswerLimit = 100 * time.Millisecond
	defer func() { stopAnswerLimit = old }()
	gate := make(chan struct{})
	f.prov1.actionGate.Store(gate)
	time.AfterFunc(300*time.Millisecond, func() { close(gate) })
	began := time.Now()
	code, body := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", code, body)
	}
	if elapsed := time.Since(began); elapsed > 2*time.Second {
		t.Fatalf("a delete waited %s for a provider that needs longer", elapsed)
	}
	if got, _ := parseDeleteBody(body); got != "deleting" {
		t.Fatalf("delete answer = %s", body)
	}
	end := time.Now().Add(2 * time.Second)
	for {
		rows, err := f.store.DueProviderDeletes(context.Background(), f.br.Now().Unix())
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 || time.Now().After(end) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), f.br.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("the delete row is still queued: %+v", rows)
	}
	if got := f.prov1.deletes.Load(); got != 1 {
		t.Fatalf("the provider was asked %d times", got)
	}
}

func TestRetryPassSendsNoDeleteWhileOneIsUnderWay(t *testing.T) {
	f := stopTestFixture(t)
	setStopClock(f, stopTestT0)
	sbx, _ := stopTestCreate(t, f)
	old := stopAnswerLimit
	stopAnswerLimit = 5 * time.Second
	defer func() { stopAnswerLimit = old }()
	gate := make(chan struct{})
	f.prov1.actionGate.Store(gate)
	inFlight := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
		inFlight <- code
	}()
	for end := time.Now().Add(2 * time.Second); f.prov1.deletes.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the delete never reached the provider")
		}
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), f.br.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("no delete row to retry")
	}
	if err := f.br.runDeletePass(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got != 1 {
		t.Fatalf("the retry pass asked the provider %d times while a delete was under way", got)
	}
	close(gate)
	if code := <-inFlight; code != http.StatusAccepted {
		t.Fatalf("the delete under way answered %d", code)
	}
}

func parseDeleteBody(body []byte) (string, bool) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return "", false
	}
	state, _ := m["state"].(string)
	return state, true
}
