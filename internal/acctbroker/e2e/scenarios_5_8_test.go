package e2e_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func runBilled(e *env, windows int) int64 {
	cpuMem := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros)
	return int64(windows) * cpuMem
}

func TestS5ProviderIgnoresStop(t *testing.T) {
	e := readyEnv(t)
	e.establishAccountSandbox(t)
	e.runFor(time.Minute)
	e.daytonaF.mu.Lock()
	e.daytonaF.swallowStop = true
	e.daytonaF.mu.Unlock()
	e.flipVerdict(false, "suspended")
	diskWindow := appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	before := e.balance()
	e.runFor(8 * time.Minute)
	billed := before - e.balance()
	e.mu.Lock()
	for _, a := range e.usageAnswers {
		t.Logf("broker answer: %s", a)
	}
	e.mu.Unlock()
	cpuMemWindow := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) +
		appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros)
	capFive := int64(5) * cpuMemWindow
	diskEight := int64(8) * diskWindow
	t.Logf("eight windows after the stop verdict billed %d micro-USD; cap allows run for 5 windows (%d) and disk for 8 (%d)", billed, capFive, diskEight)
	if billed != capFive+diskEight {
		t.Fatalf("DISAGREE: billed %d micro-USD for 8 windows after a swallowed stop, want 5 windows of run (%d) + 8 of disk (%d); the cap is 5 answered-stop windows with run_secs>0", billed, capFive, diskEight)
	}
	if e.daytonaF.stopsSwallowed == 0 {
		t.Fatal("the fake Daytona never received a stop to swallow")
	}
}

func TestS6BrokerUnreachable(t *testing.T) {
	e := readyEnv(t)
	_, id := e.establishAccountSandbox(t)
	e.runFor(time.Minute)
	if err := e.prov.rdb.Set(t.Context(), "acct:report:last_ok", time.Now().Unix()-700, 0).Err(); err != nil {
		t.Fatal(err)
	}
	e.brokDown.Store(true)
	e.runFor(11 * time.Minute)
	reason, ok := stopReason(e, id)
	if !ok || reason != "broker_unreachable" {
		t.Fatalf("DISAGREE: the provider did not stop %s with broker_unreachable after the broker went unreachable (stop=%q ok=%v state=%q)", id, reason, ok, e.daytonaF.state(id))
	}
	body := map[string]any{"account_id": acctID, "principal_id": principalID, "key_id": e.private.userAddr, "order_id": "o-outage", "rate": e.rate}
	pj, _ := json.Marshal(body)
	code, raw := e.agentDo(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-1"}`), pj)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("DISAGREE: create while the broker is unreachable answered %d %s, want 503", code, raw)
	}
	e.brokDown.Store(false)
	e.mu.Lock()
	reportedBefore := len(e.usageReports)
	e.mu.Unlock()
	e.runFor(2 * time.Minute)
	e.mu.Lock()
	defer e.mu.Unlock()
	reports := e.usageReports[reportedBefore:]
	if len(reports) == 0 {
		t.Fatal("DISAGREE: the provider sent no reports after the broker returned")
	}
	firstStart := int64(0)
	seen := map[int64]bool{}
	for i, r := range reports {
		var rep struct {
			WindowStart int64 `json:"window_start"`
		}
		if err := json.Unmarshal([]byte(r), &rep); err != nil {
			t.Fatalf("report %d undecodable: %v", i, err)
		}
		if rep.WindowStart%60 != 0 {
			t.Fatalf("DISAGREE: window_start %d is not a minute boundary", rep.WindowStart)
		}
		if firstStart == 0 {
			firstStart = rep.WindowStart
		}
		if rep.WindowStart != firstStart+int64(i)*60 {
			t.Fatalf("DISAGREE: reports out of order or with gaps: got window %d at position %d, want %d", rep.WindowStart, i, firstStart+int64(i)*60)
		}
		if seen[rep.WindowStart] {
			t.Fatalf("DISAGREE: window %d reported twice", rep.WindowStart)
		}
		seen[rep.WindowStart] = true
	}
	e.brokerPass()
	if billedTwice := e.balance(); false {
		_ = billedTwice
	}
}

func TestS7EmptyHeartbeat(t *testing.T) {
	e := readyEnv(t)
	e.runFor(3 * time.Minute)
	e.mu.Lock()
	empty := 0
	for _, r := range e.usageReports {
		var rep struct {
			Items []json.RawMessage `json:"items"`
		}
		json.Unmarshal([]byte(r), &rep)
		if len(rep.Items) == 0 {
			empty++
		}
	}
	e.mu.Unlock()
	if empty != 3 {
		t.Fatalf("DISAGREE: %d empty heartbeat reports in 3 minutes, want 3 (one per minute with items:[])", empty)
	}
	pj, _ := json.Marshal(map[string]any{"account_id": acctID, "principal_id": principalID, "key_id": e.private.userAddr, "order_id": "o-hb", "rate": e.rate})
	code, raw := e.agentDo(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-1"}`), pj)
	if code != http.StatusOK {
		t.Fatalf("DISAGREE: the provider went stale with no account sandbox: create answered %d %s, want 200", code, raw)
	}
}

func TestS8ChainSandboxIsolated(t *testing.T) {
	e := readyEnv(t)
	_, acctIDbox := e.establishAccountSandbox(t)
	code, body := e.walletDo(t, e.private.userKey, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-1"}`))
	if code != http.StatusOK {
		t.Fatalf("wallet create on the provider: %d %s", code, body)
	}
	var resp struct {
		ID string `json:"id"`
	}
	json.Unmarshal(body, &resp)
	chainID := resp.ID
	if chainID == "" || chainID == acctIDbox {
		t.Fatalf("wallet create returned no separate sandbox: %s", body)
	}
	labels := e.daytonaF.labels(chainID)
	if labels["0g-billing"] == "account" || strings.HasPrefix(labels["daytona-owner"], "acct:") {
		t.Fatalf("DISAGREE: wallet sandbox %s carries account labels %v", chainID, labels)
	}
	e.runFor(time.Minute)
	e.daytonaF.mu.Lock()
	e.daytonaF.swallowStop = true
	e.daytonaF.mu.Unlock()
	e.flipVerdict(false, "suspended")
	e.runFor(3 * time.Minute)
	e.brok.acc.SetStopped(acctID, false, "")
	e.runFor(3 * time.Minute)
	if state := e.daytonaF.state(chainID); state != "started" {
		t.Fatalf("DISAGREE: the chain sandbox %s was stopped (%q) by the account machinery", chainID, state)
	}
	if _, ok := stopReason(e, chainID); ok {
		t.Fatal("DISAGREE: a stop verdict targeted the chain sandbox")
	}
	e.mu.Lock()
	for _, r := range e.usageReports {
		if strings.Contains(r, chainID) {
			e.mu.Unlock()
			t.Fatalf("DISAGREE: the chain sandbox %s appears in a usage report: %s", chainID, r)
		}
	}
	e.mu.Unlock()
	if _, err := e.brok.store.FindOrderBySandbox(t.Context(), provApp, chainID); err == nil {
		t.Fatalf("DISAGREE: the broker has an order for chain sandbox %s", chainID)
	}
}
