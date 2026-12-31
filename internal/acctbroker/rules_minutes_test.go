package acctbroker

// What a minute's report is billed and answered: when it comes twice, when it
// tells of the time before the create, and when it is very long. Written from
// the rules like the others.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func (f *userFixture) accServe(t *testing.T, clock *accClock, serve bool, reason string) {
	t.Helper()
	v := f.accounts.verdicts["acc-1/pr-1/"+f.addr]
	v.Serve, v.Reason = serve, reason
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = v
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		Serve: serve, Reason: reason, RefreshedAt: clock.at.Load()}); err != nil {
		t.Fatal(err)
	}
}

// The answer to a report is lost, the provider sends the minute again. What holds
// by then is the answer: the order of a minute ago would stop what was started since.
func TestRuleAMinuteSentAgainIsAnsweredAsThingsStandNow(t *testing.T) {
	var (
		goOn  = ItemAnswer{Verdict: "continue"}
		asked = ItemAnswer{Verdict: "stop", Reason: "stop_asked"}
		broke = ItemAnswer{Verdict: "stop", Reason: "no_funds"}
	)
	for _, c := range []struct {
		name          string
		before, since func(t *testing.T, f *userFixture, clock *accClock, id string)
		first, again  ItemAnswer
	}{
		{"started since", func(t *testing.T, f *userFixture, _ *accClock, id string) { f.press(t, "stop", id, http.StatusOK) },
			func(t *testing.T, f *userFixture, _ *accClock, id string) { f.press(t, "start", id, http.StatusOK) }, asked, goOn},
		{"topped up and started since", func(t *testing.T, f *userFixture, clock *accClock, _ string) { f.accServe(t, clock, false, "no_funds") },
			func(t *testing.T, f *userFixture, clock *accClock, id string) {
				f.accServe(t, clock, true, "")
				f.press(t, "start", id, http.StatusOK)
			}, broke, goOn},
		{"stopped since", nil, func(t *testing.T, f *userFixture, _ *accClock, id string) { f.press(t, "stop", id, http.StatusOK) }, goOn, asked},
		{"out of money since", nil, func(t *testing.T, f *userFixture, clock *accClock, _ string) { f.accServe(t, clock, false, "no_funds") }, goOn, broke},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _, clock := accFixture(t)
			alerts := &recordingAlerter{}
			f.br.Alerter = alerts
			id := f.accCreate(t)
			clock.to(accT0 + 240)
			if c.before != nil {
				c.before(t, f, clock, id)
			}
			clock.to(accT0 + 245)
			first, secs, disk := f.accReport(t, accT0+120, map[string]int64{id: 60})
			if first[id] != c.first || secs[id] != 60 || !disk[id] {
				t.Fatalf("the first time: %+v, %d s, disk %v", first[id], secs[id], disk[id])
			}
			clock.to(accT0 + 270)
			c.since(t, f, clock, id)
			reason := f.accEntry(t, id)["stop_reason"]
			clock.to(accT0 + 305)
			again, secs, disk := f.accReport(t, accT0+120, map[string]int64{id: 60})
			if again[id] != c.again || secs[id] != 0 || disk[id] {
				t.Errorf("sent again: %+v, %d s and disk %v charged; want %+v and nothing", again[id], secs[id], disk[id], c.again)
			}
			if now := f.accEntry(t, id)["stop_reason"]; now != reason {
				t.Errorf("the minute sent again changed the reason in the list from %v to %v", reason, now)
			}
			if n := len(alerts.ofKind(alert.KindIdempotencyConflict)); n != 0 {
				t.Errorf("%d alerts about the same numbers", n)
			}
			if _, secs, _ := f.accReport(t, accT0+120, map[string]int64{id: 59}); secs[id] != 0 || len(alerts.ofKind(alert.KindIdempotencyConflict)) != 1 {
				t.Errorf("other numbers for the same minute: %d s charged, %d alerts", secs[id], len(alerts.ofKind(alert.KindIdempotencyConflict)))
			}
		})
	}
}

// Nothing ran before the broker took the create on, whatever a provider or its
// clock says. The disk of a minute that is accepted is billed as ever.
func TestRuleNothingRanBeforeTheCreate(t *testing.T) {
	f, _, clock := accFixture(t)
	clock.to(accT0 + 40)
	id := f.accCreate(t)
	clock.to(accT0 + 65)
	for start, want := range map[int64]int64{-600: 0, -120: 0, -60: 0, 0: 20} {
		if _, secs, _ := f.accReport(t, accT0+start, map[string]int64{id: 60}); secs[id] != want {
			t.Errorf("ordered at T0+40, the minute from T0%+d: %d s charged, want %d", start, secs[id], want)
		}
	}
	clock.to(accT0 + 125)
	if _, secs, _ := f.accReport(t, accT0+60, map[string]int64{id: 60}); secs[id] != 60 {
		t.Errorf("the first full minute: %d s charged", secs[id])
	}
}

func TestRuleAReportMayNameThousandsOfSandboxes(t *testing.T) {
	f, _, clock := accFixture(t)
	const mine = 5000
	if _, err := f.store.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < ?1-1)
		INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,
			cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
		SELECT 'o-'||i, 'prov-1', 's-'||i, 'acc-1', 'pr-1', ?2, 2, 4, 10, 100, 100, 100, 'open', ?3, ?3, ?3 FROM n`, mine, f.addr, accT0); err != nil {
		t.Fatal(err)
	}
	f.accServe(t, clock, true, "")
	report := func(start int64, named int) (map[string]ItemAnswer, []AccountItem, time.Duration) {
		t.Helper()
		items := make([]UsageItem, named)
		for i := range items {
			items[i] = UsageItem{SandboxID: fmt.Sprintf("s-%d", i), OrderID: fmt.Sprintf("o-%d", i), AccountID: "acc-1",
				CPU: 2, MemGB: 4, DiskGB: 10, RunSecs: 60, Present: true}
		}
		raw, err := json.Marshal(UsageReport{WindowStart: start, WindowEnd: start + 60, Items: items})
		if err != nil {
			t.Fatal(err)
		}
		clock.to(start + 65)
		begun := time.Now()
		code, body, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
		took := time.Since(begun)
		if err != nil || code != http.StatusOK || len(answers) != named {
			t.Fatalf("a report of %d sandboxes: %d %.200s %v", named, code, body, err)
		}
		return answers, billed, took
	}
	for i, c := range []struct {
		start         int64
		named, billed int
	}{{0, mine, mine}, {0, mine, 0}, {60, maxReportItems, mine}} {
		answers, billed, took := report(accT0+c.start, c.named)
		if len(billed) != 3*c.billed {
			t.Errorf("report %d: %d charges, want three for each of %d sandboxes", i, len(billed), c.billed)
		}
		for id, answer := range answers {
			var n int
			fmt.Sscanf(id, "s-%d", &n)
			want := ItemAnswer{Verdict: "continue"}
			if n >= mine {
				want = ItemAnswer{Verdict: "stop", Reason: "unknown_order"}
			}
			if answer != want {
				t.Fatalf("report %d: %s is answered %+v, want %+v", i, id, answer, want)
			}
		}
		if took > 10*time.Second*raceSlowdown {
			t.Errorf("report %d of %d sandboxes took %s", i, c.named, took)
		}
		t.Logf("report %d of %d sandboxes took %s", i, c.named, took.Round(time.Millisecond))
	}
	waiting, err := f.store.PendingOutboxWaiting(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("charges that wait: %+v", waiting)
}

// A provider is paid for its own orders alone: the order, the sandbox and the
// account that it names have to belong together, and to it.
func TestRuleAProviderBillsItsOwnOrdersOnly(t *testing.T) {
	f := newUsageFixture(t)
	for _, o := range []*Order{
		openOrder("ord-own", "prov-1", "sbx-own", "acc-1", "pr-1", "key-1"),
		openOrder("ord-other", "prov-2", "sbx-other", "acc-1", "pr-1", "key-1"),
	} {
		if err := f.store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []struct {
		name, order, sandbox, account string
		billed                        bool
	}{
		{"another provider's order", "ord-other", "sbx-other", "acc-1", false},
		{"its own order with another sandbox", "ord-own", "sbx-else", "acc-1", false},
		{"its own order with another account", "ord-own", "sbx-own", "acc-2", false},
		{"its own", "ord-own", "sbx-own", "acc-1", true},
	} {
		_, items, code, answers := f.report(t, func(body map[string]any) {
			body["window_start"], body["window_end"] = 1800000000-60*(i+1), 1800000000-60*i
			body["items"] = []map[string]any{{"sandbox_id": c.sandbox, "order_id": c.order, "account_id": c.account,
				"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false}}
		})
		want := ItemAnswer{Verdict: "stop", Reason: "unknown_order"}
		if c.billed {
			want = ItemAnswer{Verdict: "continue"}
		}
		if code != http.StatusOK || answers[c.sandbox] != want || (len(items) > 0) != c.billed {
			t.Errorf("%s: %d %+v, billed %+v", c.name, code, answers[c.sandbox], items)
		}
	}
}
