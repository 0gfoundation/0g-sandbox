package e2e_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func stopReason(e *env, id string) (string, bool) {
	v, ok := e.provStops.Load(id)
	r, _ := v.(string)
	return r, ok
}

func reportItems(e *env, id string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, r := range e.usageReports {
		var rep struct {
			Items []struct {
				SandboxID string `json:"sandbox_id"`
				RunSecs   int    `json:"run_secs"`
				Closed    bool   `json:"closed"`
				Present   bool   `json:"present"`
			} `json:"items"`
		}
		if json.Unmarshal([]byte(r), &rep) != nil {
			continue
		}
		for _, it := range rep.Items {
			if it.SandboxID == id || id == "*" {
				out = append(out, r)
			}
		}
	}
	return out
}

func TestS3StopStartDelete(t *testing.T) {
	e := readyEnv(t)
	orderID, id := e.establishAccountSandbox(t)
	e.runFor(45 * time.Second)
	code, body := e.userDo(t, http.MethodPost, "/api/sandbox/"+id+"/stop", []byte("{}"))
	if code != http.StatusOK {
		t.Fatalf("stop through broker: %d %s", code, body)
	}
	e.runFor(15 * time.Second)
	full := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	diskWindow := appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	untilTheStop := appauth.Amount(2*45*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*45*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	if spent := startBalance - e.balance(); spent != untilTheStop {
		t.Fatalf("DISAGREE: first window billed %d, want %d (the stop was asked for in its second 45)", spent, untilTheStop)
	}
	b1 := e.balance()
	e.runFor(2 * time.Minute)
	if stopped := b1 - e.balance(); stopped != 2*diskWindow {
		t.Fatalf("DISAGREE: two stopped windows billed %d, want disk only %d (run_secs must be 0 while stopped)", stopped, 2*diskWindow)
	}
	code, body = e.userDo(t, http.MethodPost, "/api/sandbox/"+id+"/start", []byte("{}"))
	if code != http.StatusOK {
		t.Fatalf("start through broker: %d %s", code, body)
	}
	if err := e.prov.sampler.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.runFor(45 * time.Second)
	e.runFor(15 * time.Second)
	if started := b1 - e.balance() - 2*diskWindow; started != full {
		t.Fatalf("DISAGREE: window after start billed %d, want full %d (cpu+mem resumed)", started, full)
	}
	e.runFor(30 * time.Second)
	code, body = e.userDo(t, http.MethodDelete, "/api/sandbox/"+id, nil)
	if code >= 300 {
		t.Fatalf("delete through broker: %d %s", code, body)
	}
	b2 := e.balance()
	e.runFor(time.Minute)
	closedBilled := b2 - e.balance()
	t.Logf("the closed:true window billed %d micro-USD (run seconds observed before the delete)", closedBilled)
	partialRun := appauth.Amount(2*30*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*30*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	if closedBilled != partialRun {
		e.mu.Lock()
		for _, r := range e.usageReports {
			if contains(r, id) && contains(r, `"closed":true`) {
				t.Logf("closed item: %s", r)
			}
		}
		for _, a := range e.usageAnswers {
			t.Logf("answer: %s", a)
		}
		e.mu.Unlock()
		t.Fatalf("DISAGREE: the closed:true window billed %d, want %d (the delete came 30 seconds into the window)", closedBilled, partialRun)
	}
	e.runFor(time.Minute)
	if billed := b2 - e.balance() - closedBilled; billed != 0 {
		t.Fatalf("DISAGREE: %d micro-USD billed after the closed:true window, want 0", billed)
	}
	for _, r := range reportItems(e, id) {
		t.Logf("report for %s: %s", id, r)
	}
	e.mu.Lock()
	for _, a := range e.usageAnswers {
		t.Logf("answer: %s", a)
	}
	e.mu.Unlock()
	closedItems := 0
	for _, r := range reportItems(e, id) {
		var rep struct {
			Items []struct {
				SandboxID string `json:"sandbox_id"`
				Closed    bool   `json:"closed"`
			} `json:"items"`
		}
		json.Unmarshal([]byte(r), &rep)
		for _, it := range rep.Items {
			if it.SandboxID == id && it.Closed {
				closedItems++
			}
		}
	}
	if closedItems != 1 {
		t.Fatalf("DISAGREE: %d closed:true items for %s, want exactly 1 (reports: %v)", closedItems, id, reportItems(e, id))
	}
	order, err := e.brok.store.GetOrder(t.Context(), orderID)
	if err != nil || order.State != acctbroker.OrderClosed {
		t.Fatalf("broker order state = %v %v, want closed", order, err)
	}
	orderKey, err := e.prov.rdb.Get(t.Context(), "acctorder:"+orderID).Result()
	if err != nil || !strings.Contains(orderKey, `"state":"closed"`) {
		t.Fatalf("provider order key = %q %v, want state closed", orderKey, err)
	}
	if state := e.daytonaF.state(id); state == "started" {
		t.Fatalf("daytona still runs %s", id)
	}
}

func TestS4VerdictFlip(t *testing.T) {
	e := readyEnv(t)
	_, id := e.establishAccountSandbox(t)
	e.runFor(time.Minute)
	e.runFor(time.Minute)
	e.flipVerdict(false, "suspended")
	e.runFor(time.Minute)
	reason, ok := stopReason(e, id)
	if !ok {
		t.Fatalf("DISAGREE: the provider did not stop %s after the verdict flipped (state %q)", id, e.daytonaF.state(id))
	}
	t.Logf("verdict-flip stop reason: %q", reason)
	if state := e.daytonaF.state(id); state != "stopped" {
		t.Fatalf("DISAGREE: sandbox state after stop verdict = %q, want stopped (stop only, no archive)", state)
	}
	code, body := e.userDo(t, http.MethodPost, "/api/sandbox/"+id+"/start", []byte("{}"))
	if code != http.StatusForbidden {
		t.Fatalf("DISAGREE: start under a stop verdict answered %d %s, want 403", code, body)
	}
	e.runFor(time.Minute)
	e.flipVerdict(true, "")
	e.runFor(time.Minute)
	code, body = e.userDo(t, http.MethodPost, "/api/sandbox/"+id+"/start", []byte("{}"))
	if code != http.StatusOK {
		t.Fatalf("DISAGREE: start after the verdict serves again answered %d %s", code, body)
	}
	if err := e.prov.sampler.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.runFor(45 * time.Second)
	e.runFor(15 * time.Second)
	before := e.balance()
	e.runFor(45 * time.Second)
	e.runFor(15 * time.Second)
	resumed := before - e.balance()
	full := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	if resumed != full {
		t.Fatalf("DISAGREE: the first window after resume billed %d, want %d (cpu+mem resumed)", resumed, full)
	}
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}
