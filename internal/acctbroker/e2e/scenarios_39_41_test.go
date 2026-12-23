package e2e_test

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

var dearRate = appauth.Rate{CPUKSecMicros: 9000, MemGBKSecMicros: 9000, DiskGBKMinMicros: 9000}

func (e *env) providerCreates() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, c := range e.providerCalls {
		if c.Method == http.MethodPost && c.Path == "/api/sandbox" {
			n++
		}
	}
	return n
}

func (e *env) unsettled(t *testing.T) int {
	t.Helper()
	all, err := e.brok.store.ListOrdersByAccount(t.Context(), acctID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, o := range all {
		if o.State == acctbroker.OrderPlacing {
			n++
		}
	}
	return n
}

func TestS39AnUnansweredCreateTriesNobodyElse(t *testing.T) {
	e := readyEnv(t)
	s := e.openShop(t, dearRate, "two-", "")
	e.loseCreateAnswers.Store(1)
	code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1"}`)
	if code != http.StatusGatewayTimeout || out["error"] != "create_unanswered" || out["provider_app_id"] != provApp {
		t.Errorf("a create whose answer was lost: %d %v, want 504 create_unanswered naming %s", code, out, provApp)
	}
	if n := s.daytonaF.createCount(); n != 0 {
		t.Errorf("the second provider got %d creates, want none", n)
	}
	e.runFor(165 * time.Second)
	if n := e.providerCreates(); n != 1 {
		t.Errorf("165 seconds after the create the provider had %d create calls, want only the user's", n)
	}
	e.runFor(3 * time.Minute)
	if n, m := e.daytonaF.count()+s.daytonaF.count(), e.unsettled(t); n != 0 || m != 0 {
		t.Errorf("after the reaper %d sandboxes and %d unsettled orders are left, want none", n, m)
	}
	if billed := startBalance - e.balance(); billed != 0 {
		t.Errorf("billed %d for a create the user never got", billed)
	}
}

func TestS40DeleteWhileTheProviderIsAway(t *testing.T) {
	e := readyEnv(t)
	s := e.openShop(t, cheapRate, "two-", "")
	id := e.placedAt(t, `{"snapshot":"snap-1"}`, shopApp)
	e.runFor(2 * time.Minute)
	s.close()
	code, out := e.user(t, http.MethodDelete, "/api/sandbox/"+id, "")
	if code != http.StatusAccepted || out["id"] != id || out["state"] != "deleting" {
		t.Errorf("a delete the provider cannot take now: %d %v, want 202 with id and state deleting", code, out)
	}
	if open := e.openOrders(t); len(open) != 0 {
		t.Fatalf("open orders after the delete = %+v", open)
	}
	b0 := e.balance()
	e.runFor(3 * time.Minute)
	s.open(s.addr)
	e.runFor(10 * time.Minute)
	if n := s.daytonaF.count(); n != 0 {
		t.Errorf("%d sandboxes left at the provider ten minutes after it came back", n)
	}
	disk := 3 * appauth.Amount(10*1000, cheapRate.DiskGBKMinMicros)
	if billed := b0 - e.balance(); billed > disk {
		t.Errorf("billed %d after the delete, want at most the disk of the three windows a closed order still takes (%d)", billed, disk)
	}
}

func TestS41UserHangsUpDuringACreate(t *testing.T) {
	e := readyEnv(t)
	s := e.openShop(t, dearRate, "two-", "")
	release := e.daytonaF.holdCreates()
	e.hangUp(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1"}`)
	release()
	e.waitFor(t, "the sandbox at the provider", func() bool { return e.daytonaF.count() == 1 })
	if n := s.daytonaF.createCount(); n != 0 {
		t.Errorf("the second provider got %d creates, want none", n)
	}
	e.runFor(10 * time.Minute)
	if n, m, open := e.daytonaF.count(), e.unsettled(t), len(e.openOrders(t)); n != 0 || m != 0 || open != 0 {
		t.Errorf("%d sandboxes, %d unsettled and %d open orders are left, want none", n, m, open)
	}
	if billed := startBalance - e.balance(); billed != 0 {
		t.Errorf("billed %d for a create nobody waited for", billed)
	}
	e.placedAt(t, `{"snapshot":"snap-1"}`, provApp)
}

func (e *env) hangUp(t *testing.T, method, path, body string) {
	t.Helper()
	hdr, err := e.signUserHeaders(method, path, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.brok.srv.URL+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("the call was supposed to be cut off, got %d", resp.StatusCode)
	}
}

func (e *env) waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %s after two seconds", what)
}
