package acctbroker

// What users, providers and the accounts can rely on when a provider is silent,
// full or dearer than before: stops, creates, prices, reports. These tests were
// written from those rules and not from the code, and name nothing inside it.
// Run them alone with -run TestRule.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

const accT0 = int64(1_800_000_000)

type accCall struct{ app, method, path string }

type accAnswer func(ctx context.Context, app, method, path string) (int, string, error)

type accGateway struct {
	mu     sync.Mutex
	calls  []accCall
	made   int
	answer accAnswer
}

func (g *accGateway) Forward(ctx context.Context, l *Listing, method, path string, _, _ []byte) (int, []byte, error) {
	g.mu.Lock()
	g.calls = append(g.calls, accCall{l.AppID, method, path})
	answer := g.answer
	g.mu.Unlock()
	code, body, err := answer(ctx, l.AppID, method, path)
	return code, []byte(body), err
}

func (g *accGateway) set(answer accAnswer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answer = answer
}

func (g *accGateway) count(app, method, suffix string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if (app == "" || c.app == app) && c.method == method && strings.HasSuffix(c.path, suffix) {
			n++
		}
	}
	return n
}

func (g *accGateway) creates() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var apps []string
	for _, c := range g.calls {
		if c.method == http.MethodPost && c.path == "/api/sandbox" {
			apps = append(apps, c.app)
		}
	}
	return strings.Join(apps, " ")
}

func (g *accGateway) forget() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = nil
}

func (g *accGateway) works(_ context.Context, app, method, path string) (int, string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case method == http.MethodPost && path == "/api/sandbox":
		g.made++
		return 200, fmt.Sprintf(`{"id":"sbx-%d","name":"n","cpu":2,"memory":4,"disk":10,"state":"started"}`, g.made), nil
	case method == http.MethodGet && path == "/api/sandbox":
		all := []string{}
		for i := 1; i <= g.made; i++ {
			all = append(all, fmt.Sprintf(`{"id":"sbx-%d","name":"n","cpu":2,"memory":4,"disk":10,"state":"started"}`, i))
		}
		return 200, "[" + strings.Join(all, ",") + "]", nil
	case method == http.MethodGet:
		return 200, `{"id":"` + path[strings.LastIndex(path, "/")+1:] + `","name":"n","cpu":2,"memory":4,"disk":10,"state":"started"}`, nil
	}
	return 200, `{}`, nil
}

func (g *accGateway) worksBut(suffix string, special accAnswer) {
	g.set(func(ctx context.Context, app, method, path string) (int, string, error) {
		if method+" "+path == suffix || strings.HasPrefix(suffix, "/") && strings.HasSuffix(path, suffix) && method == http.MethodPost {
			return special(ctx, app, method, path)
		}
		return g.works(ctx, app, method, path)
	})
}

type accClock struct{ at atomic.Int64 }

func (c *accClock) to(at int64) { c.at.Store(at) }

func accOn(f *userFixture) (*accGateway, *accClock) {
	g := &accGateway{}
	g.answer = g.works
	f.br.ProviderGateway = g
	c := &accClock{}
	c.to(accT0)
	f.br.Now = func() time.Time { return time.Unix(c.at.Load(), 0) }
	return g, c
}

func accFixture(t *testing.T) (*userFixture, *accGateway, *accClock) {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	g, c := accOn(f)
	return f, g, c
}

func accFixtureBig(t *testing.T) (*userFixture, *accGateway, *accClock) {
	t.Helper()
	f := newUserFixtureIn(t, diskTempDir(t))
	f.addListings()
	g, c := accOn(f)
	return f, g, c
}

func (f *userFixture) accCreate(t *testing.T) string {
	t.Helper()
	code, id := f.createOne(t)
	if code != http.StatusOK || id == "" {
		t.Fatalf("a create at a provider that works: %d %q", code, id)
	}
	return id
}

// accReport sends one minute and gives back the answers and the charged seconds
// and disk minutes of every sandbox.
func (f *userFixture) accReport(t *testing.T, start int64, run map[string]int64) (map[string]ItemAnswer, map[string]int64, map[string]bool) {
	t.Helper()
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen, OrderClosed)
	if err != nil {
		t.Fatal(err)
	}
	items := []map[string]any{}
	for _, o := range orders {
		if secs, named := run[o.SandboxID]; named {
			items = append(items, map[string]any{"sandbox_id": o.SandboxID, "order_id": o.ID, "account_id": o.AccountID,
				"cpu": o.CPU, "mem_gb": o.MemGB, "disk_gb": o.DiskGB, "run_secs": secs, "present": true, "closed": false})
		}
	}
	if len(items) != len(run) {
		t.Fatalf("the report names %d of %d sandboxes", len(items), len(run))
	}
	raw, _ := json.Marshal(map[string]any{"window_start": start, "window_end": start + 60, "items": items})
	code, body, answers, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != http.StatusOK {
		t.Fatalf("report of T0%+d: %d %s %v", start-accT0, code, body, err)
	}
	secs, disk := map[string]int64{}, map[string]bool{}
	mem := map[string]int64{}
	for _, it := range billed {
		switch it.SKU {
		case "cpu":
			secs[it.Resource] = it.QuantityMicros / 2000
		case "mem":
			mem[it.Resource] = it.QuantityMicros / 4000
		case "disk":
			disk[it.Resource] = it.QuantityMicros > 0
		}
	}
	for id := range run {
		if secs[id] != mem[id] {
			t.Errorf("T0%+d %s: %d s of cpu and %d s of memory charged", start-accT0, id, secs[id], mem[id])
		}
	}
	return answers, secs, disk
}

func (f *userFixture) accEntry(t *testing.T, id string) map[string]any {
	t.Helper()
	code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	var list []map[string]any
	if err := json.Unmarshal(body, &list); code != http.StatusOK || err != nil {
		t.Fatalf("list: %d %s", code, body)
	}
	var found map[string]any
	for _, e := range list {
		if e["id"] == id {
			found = e
		}
	}
	if found == nil {
		t.Fatalf("the list does not name %s: %s", id, body)
	}
	code, body = f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil)
	var one map[string]any
	if err := json.Unmarshal(body, &one); code != http.StatusOK || err != nil {
		t.Fatalf("get: %d %s", code, body)
	}
	for _, field := range []string{"provider_app_id", "rate", "hourly_micros", "stopped_hourly_micros", "ordered_at", "ordered_by", "stop_asked_at", "run_charged_until", "stop_reason", "cpu", "memory", "disk"} {
		if fmt.Sprint(one[field]) != fmt.Sprint(found[field]) {
			t.Errorf("%s: the get says %v, the list %v", field, one[field], found[field])
		}
	}
	return found
}

func (f *userFixture) accOver(t *testing.T, srv *httptest.Server, client *http.Client, method, path string) (int, map[string]any, error) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, bytes.NewReader([]byte{}))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range f.signUserReq(t, method, path, []byte{}, f.key) {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	return resp.StatusCode, body, nil
}

func TestRuleAStopCountsWhileItsProviderIsSilent(t *testing.T) {
	f, g, clock := accFixture(t)
	alerts := &recordingAlerter{}
	f.br.Alerter = alerts
	id := f.accCreate(t)
	clock.to(accT0 + 125)
	if answers, secs, _ := f.accReport(t, accT0+60, map[string]int64{id: 60}); answers[id].Verdict != "continue" || secs[id] != 60 {
		t.Fatalf("a minute before the stop: %+v, %d s charged", answers[id], secs[id])
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != nil || e["stop_reason"] != nil {
		t.Errorf("before any stop the entry says %v %v", e["stop_asked_at"], e["stop_reason"])
	}

	release := make(chan struct{})
	var ended atomic.Int64
	g.worksBut("/stop", func(ctx context.Context, _, _, _ string) (int, string, error) {
		if at, limited := ctx.Deadline(); limited && time.Until(at) < 20*time.Second {
			t.Errorf("the call to the provider has only %s", time.Until(at))
		}
		select {
		case <-release:
			ended.Store(1)
			return 200, `{}`, nil
		case <-ctx.Done():
			ended.Store(2)
			return 0, "", ErrRequestUnanswered
		}
	})
	srv := httptest.NewServer(f.br.Handler())
	defer srv.Close()
	client := &http.Client{Timeout: 40 * time.Second}
	clock.to(accT0 + 150)
	type answer struct {
		code int
		body map[string]any
		err  error
		took time.Duration
	}
	stop := func() chan answer {
		out := make(chan answer, 1)
		go func() {
			begun := time.Now()
			code, body, err := f.accOver(t, srv, client, http.MethodPost, "/api/sandbox/"+id+"/stop")
			out <- answer{code, body, err, time.Since(begun)}
		}()
		return out
	}
	first := stop()
	time.Sleep(1500 * time.Millisecond)
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+150) {
		t.Errorf("while the provider is asked the entry says stop_asked_at %v, want %d", e["stop_asked_at"], accT0+150)
	}
	second := stop()
	for i, ch := range []chan answer{first, second} {
		a := <-ch
		if a.err != nil || a.code != http.StatusAccepted || a.body["id"] != id || a.body["state"] != "stopping" || len(a.body) != 2 {
			t.Fatalf("stop %d at a silent provider: %d %v %v, want 202 stopping", i+1, a.code, a.body, a.err)
		}
		if a.took > 11500*time.Millisecond {
			t.Errorf("stop %d was answered after %s", i+1, a.took)
		}
	}
	if n := g.count("prov-1", http.MethodPost, "/stop"); n != 1 {
		t.Errorf("two stops at once sent %d calls to the provider, want 1", n)
	}
	if ended.Load() != 0 {
		t.Errorf("the call to the provider ended with the user's request (%d)", ended.Load())
	}

	clock.to(accT0 + 185)
	answers, secs, disk := f.accReport(t, accT0+120, map[string]int64{id: 60})
	if answers[id] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) || secs[id] != 30 || !disk[id] {
		t.Errorf("the minute of the stop: %+v, %d s and disk %v charged; want stop/stop_asked, 30 s, disk", answers[id], secs[id], disk[id])
	}
	clock.to(accT0 + 245)
	if answers, secs, disk = f.accReport(t, accT0+180, map[string]int64{id: 0}); answers[id].Verdict != "continue" || secs[id] != 0 || !disk[id] {
		t.Errorf("a minute without a run second during the stop: %+v, %d s, disk %v", answers[id], secs[id], disk[id])
	}
	for m := int64(4); m < 13; m++ {
		clock.to(accT0 + m*60 + 65)
		answers, secs, disk = f.accReport(t, accT0+m*60, map[string]int64{id: 60})
		if answers[id] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) || secs[id] != 0 || !disk[id] {
			t.Errorf("minute %d after the stop: %+v, %d s and disk %v charged; want stop/stop_asked, 0 s, disk", m, answers[id], secs[id], disk[id])
		}
	}
	if n := len(alerts.ofKind(alert.KindProviderIgnoresStop)); n != 1 {
		t.Errorf("a provider that let it run eight minutes after it was told: %d alerts, want 1", n)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+150) || e["stop_reason"] != "stop_asked" {
		t.Errorf("the entry says %v %v, want the first stop's time and stop_asked", e["stop_asked_at"], e["stop_reason"])
	}

	close(release)
	for until := time.Now().Add(3 * time.Second); ended.Load() == 0 && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}
	if ended.Load() != 1 {
		t.Errorf("the call to the provider did not live on until its answer (%d)", ended.Load())
	}
	g.set(g.works)
	time.Sleep(50 * time.Millisecond)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Errorf("a later stop at a provider that answers again: %d %s", code, body)
	}
	if n := g.count("prov-1", http.MethodPost, "/stop"); n != 2 {
		t.Errorf("after the first call ended a new stop makes %d calls in all, want 2", n)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+150) {
		t.Errorf("a stop while one is in force moved the time to %v", e["stop_asked_at"])
	}

	clock.to(accT0 + 810)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("the start: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != nil || e["stop_reason"] != nil {
		t.Errorf("after the start the entry says %v %v", e["stop_asked_at"], e["stop_reason"])
	}
	clock.to(accT0 + 910)
	for _, w := range []struct{ start, run, want int64 }{{780, 60, 30}, {840, 60, 60}} {
		answers, secs, disk = f.accReport(t, accT0+w.start, map[string]int64{id: w.run})
		if answers[id].Verdict != "continue" || secs[id] != w.want || !disk[id] {
			t.Errorf("window T0+%d, started at T0+810: %+v, %d s charged, want continue and %d s", w.start, answers[id], secs[id], w.want)
		}
	}
}

func TestRuleALateMinuteOfAStopThatIsOverStaysFree(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	other := f.accCreate(t)
	clock.to(accT0 + 70)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	clock.to(accT0 + 190)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	clock.to(accT0 + 400)
	for _, w := range []struct{ start, run, want int64 }{
		{0, 60, 60}, {60, 60, 10}, {60 + 60, 60, 0}, {180, 60, 50}, {240, 60, 60},
	} {
		answers, secs, disk := f.accReport(t, accT0+w.start, map[string]int64{id: w.run, other: 60})
		if answers[id].Verdict != "continue" || secs[id] != w.want || !disk[id] {
			t.Errorf("window T0+%d, stopped T0+70 to T0+190: %+v, %d s charged, want continue and %d", w.start, answers[id], secs[id], w.want)
		}
		if answers[other].Verdict != "continue" || secs[other] != 60 {
			t.Errorf("window T0+%d of the sandbox beside it: %+v, %d s charged", w.start, answers[other], secs[other])
		}
	}
}

func TestRuleOnlyTheSecondsOutsideTheStopAreTheLimit(t *testing.T) {
	for _, c := range []struct{ stopAt, run, want int64 }{
		{90, 20, 20}, {90, 45, 30}, {90, 30, 30}, {60, 60, 0}, {119, 60, 59}, {120, 60, 60}, {61, 60, 1},
	} {
		f, _, clock := accFixture(t)
		id := f.accCreate(t)
		clock.to(accT0 + c.stopAt)
		if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
			t.Fatalf("stop: %d %s", code, body)
		}
		clock.to(accT0 + 130)
		if _, secs, disk := f.accReport(t, accT0+60, map[string]int64{id: c.run}); secs[id] != c.want || !disk[id] {
			t.Errorf("stopped at T0+%d, %d s reported for T0+60…120: %d charged, want %d", c.stopAt, c.run, secs[id], c.want)
		}
	}
}

func TestRuleWhatTheProviderSaysToAStop(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		err    error
		want   int
	}{
		{"stopped", 200, `{"id":"sbx-1","state":"stopping"}`, nil, 200},
		{"no content", 204, ``, nil, 200},
		{"gone", 404, `{"error":"not found"}`, nil, 404},
		{"somebody else's 404", 404, `<html>not found</html>`, nil, 202},
		{"still coming up", 400, `{"error":"Sandbox is not started"}`, nil, 202},
		{"state is changing", 409, `{"error":"Sandbox state change in progress"}`, nil, 202},
		{"refuses the broker", 401, `{"error":"appauth"}`, nil, 202},
		{"forbidden", 403, `{"error":"no"}`, nil, 202},
		{"busy", 429, `{"error":"slow down"}`, nil, 202},
		{"broken", 500, `{"error":"x"}`, nil, 202},
		{"proxy page", 502, `<html>`, nil, 202},
		{"away", 503, ``, nil, 202},
		{"unsent", 0, ``, ErrRequestUnsent, 202},
		{"unanswered", 0, ``, ErrRequestUnanswered, 202},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, g, clock := accFixture(t)
			id := f.accCreate(t)
			g.worksBut("/stop", func(context.Context, string, string, string) (int, string, error) { return c.status, c.body, c.err })
			clock.to(accT0 + 30)
			begun := time.Now()
			code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil)
			if code != c.want && !(c.want == 200 && code/100 == 2 && code != 202) {
				t.Errorf("answered %d %s, want %d", code, body, c.want)
			}
			if c.want == 202 {
				var got map[string]any
				json.Unmarshal(body, &got)
				if got["id"] != id || got["state"] != "stopping" {
					t.Errorf("the answer is %s", body)
				}
			}
			if took := time.Since(begun); took > 2*time.Second {
				t.Errorf("a provider that answers at once took the stop %s", took)
			}
			if n := g.count("", http.MethodPost, "/stop"); n != 1 {
				t.Errorf("%d calls, want 1", n)
			}
			// Nobody can say that it stopped, so it counts from two minutes after the start.
			from := map[bool]int64{true: 120, false: 30}[c.want == http.StatusAccepted]
			for _, start := range []int64{0, 60, 120} {
				clock.to(accT0 + start + 65)
				answers, secs, disk := f.accReport(t, accT0+start, map[string]int64{id: 60})
				if want := min(max(from-start, 0), 60); answers[id] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) || secs[id] != want || !disk[id] {
					t.Errorf("minute T0+%d: %+v, %d s charged, want stop/stop_asked and %d", start, answers[id], secs[id], want)
				}
			}
			if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+30) || e["run_charged_until"] != float64(accT0+from) || e["stop_reason"] != "stop_asked" {
				t.Errorf("the entry says %v %v %v, want the stop of T0+30, charged until T0+%d", e["stop_asked_at"], e["run_charged_until"], e["stop_reason"], from)
			}
		})
	}
}

func TestRuleAStopThatCannotBeWrittenDownIsNotSent(t *testing.T) {
	f, g, _ := accFixture(t)
	id := f.accCreate(t)
	if _, err := f.store.db.Exec(`CREATE TRIGGER acc_no_writes BEFORE UPDATE ON orders BEGIN SELECT RAISE(ABORT,'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil)
	if code != http.StatusInternalServerError {
		t.Errorf("a stop that cannot be written: %d %s, want 500", code, body)
	}
	if n := g.count("", http.MethodPost, "/stop"); n != 0 {
		t.Errorf("%d calls to the provider, want none", n)
	}
}

func TestRuleAStartEndsAStopOnlyWhenItIsTakenOn(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		err    error
		ends   bool
	}{
		{"taken on", 200, nil, true},
		{"refused 400", 400, nil, false},
		{"refused 403", 403, nil, false},
		{"refused 409", 409, nil, false},
		{"away 503", 503, nil, false},
		{"unsent", 0, ErrRequestUnsent, false},
		{"broken 500", 500, nil, true},
		{"unanswered", 0, ErrRequestUnanswered, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, g, clock := accFixture(t)
			id := f.accCreate(t)
			clock.to(accT0 + 60)
			if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != 200 {
				t.Fatalf("stop: %d %s", code, body)
			}
			clock.to(accT0 + 125)
			f.accReport(t, accT0+60, map[string]int64{id: 15})
			g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) { return c.status, `{}`, c.err })
			clock.to(accT0 + 180)
			f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil)
			clock.to(accT0 + 245)
			answers, secs, _ := f.accReport(t, accT0+180, map[string]int64{id: 60})
			e := f.accEntry(t, id)
			if c.ends {
				if answers[id].Verdict != "continue" || secs[id] != 60 || e["stop_asked_at"] != nil || e["stop_reason"] != nil {
					t.Errorf("after the start: %+v, %d s charged, entry %v %v", answers[id], secs[id], e["stop_asked_at"], e["stop_reason"])
				}
				return
			}
			if answers[id] != (ItemAnswer{Verdict: "stop", Reason: "stop_asked"}) || secs[id] != 0 {
				t.Errorf("after a refused start: %+v, %d s charged, want the stop still in force", answers[id], secs[id])
			}
			if e["stop_asked_at"] != float64(accT0+60) || e["stop_reason"] != "stop_asked" {
				t.Errorf("after a refused start the entry says %v %v", e["stop_asked_at"], e["stop_reason"])
			}
		})
	}
}

func TestRuleStopAndStartWithinOneSecond(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	inForce := func() bool { return f.accEntry(t, id)["stop_asked_at"] != nil }
	for round := 0; round < 3; round++ {
		if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != 200 || !inForce() {
			t.Fatalf("round %d, stop: %d %s, in force %v", round, code, body, inForce())
		}
		if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != 200 || inForce() {
			t.Fatalf("round %d, start: %d %s, stop in force %v", round, code, body, inForce())
		}
	}
	clock.to(accT0 + 125)
	if answers, secs, _ := f.accReport(t, accT0+60, map[string]int64{id: 60}); answers[id].Verdict != "continue" || secs[id] != 60 {
		t.Errorf("a minute later: %+v, %d s charged", answers[id], secs[id])
	}
}

func TestRuleAStoppedSandboxNoLongerHoldsMoney(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	g, clock := accOn(f)
	f.n1SetServeLeft(n1Cost10(t, f.prov1.rate))
	id := f.accCreate(t)
	clock.to(accT0 + 65)
	f.accReport(t, accT0, map[string]int64{id: 60})
	f.drainTaken(t)
	if code, _ := f.createOne(t); code != http.StatusForbidden {
		t.Fatalf("money for one, one runs: a second create answered %d", code)
	}
	g.worksBut("/stop", func(context.Context, string, string, string) (int, string, error) { return 0, "", ErrRequestUnsent })
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusAccepted {
		t.Fatalf("stop: %d %s", code, body)
	}
	_, account := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	var acc struct {
		Running   int64            `json:"running_hourly_micros"`
		Sandboxes []map[string]any `json:"sandboxes"`
	}
	json.Unmarshal(account, &acc)
	if acc.Running == 0 || len(acc.Sandboxes) != 1 || acc.Sandboxes[0]["stop_asked_at"] != float64(accT0+65) {
		t.Errorf("while it may still run and is charged the account shows %d running, %v", acc.Running, acc.Sandboxes)
	}
	if code, second := f.createOne(t); code != http.StatusForbidden {
		t.Errorf("while the first may still run and is charged a second create answered %d %s", code, second)
	}
	clock.to(accT0 + 120)
	_, account = f.call(t, http.MethodGet, "/v1/account", nil, nil)
	acc.Running = -1
	json.Unmarshal(account, &acc)
	if acc.Running != 0 {
		t.Errorf("two minutes after the start the account still shows %d running", acc.Running)
	}
	if code, second := f.createOne(t); code != http.StatusOK {
		t.Errorf("the first was stopped: a second create answered %d %s", code, second)
	}
}

func TestRuleADeleteIsAnsweredWithinTenSeconds(t *testing.T) {
	f, g, _ := accFixture(t)
	id := f.accCreate(t)
	release := make(chan struct{})
	var ended atomic.Int64
	g.worksBut("DELETE /api/sandbox/"+id, func(ctx context.Context, _, _, _ string) (int, string, error) {
		select {
		case <-release:
			ended.Store(1)
			return 200, `{}`, nil
		case <-ctx.Done():
			ended.Store(2)
			return 0, "", ErrRequestUnanswered
		}
	})
	srv := httptest.NewServer(f.br.Handler())
	defer srv.Close()
	begun := time.Now()
	code, body, err := f.accOver(t, srv, &http.Client{Timeout: 40 * time.Second}, http.MethodDelete, "/api/sandbox/"+id)
	if took := time.Since(begun); err != nil || code != http.StatusAccepted || body["state"] != "deleting" || body["id"] != id || took > 11500*time.Millisecond {
		t.Errorf("a delete at a silent provider: %d %v %v after %s, want 202 deleting within 10 s", code, body, err, took)
	}
	if ended.Load() != 0 {
		t.Errorf("the call ended with the user's request (%d)", ended.Load())
	}
	close(release)
	for until := time.Now().Add(3 * time.Second); ended.Load() == 0 && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}
	if ended.Load() != 1 {
		t.Errorf("the delete under way did not go on (%d)", ended.Load())
	}
	time.Sleep(100 * time.Millisecond)
	if pending, err := f.store.PendingDeleteForAccount(context.Background(), "acc-1", id); err != nil || pending {
		t.Errorf("confirmed, but still queued: %v %v", pending, err)
	}
}

func TestRuleSomebodyElses404EndsNoDelete(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	g.worksBut("DELETE /api/sandbox/"+id, func(context.Context, string, string, string) (int, string, error) {
		return 404, `<html>not found</html>`, nil
	})
	code, body := f.call(t, http.MethodDelete, "/api/sandbox/"+id, nil, nil)
	var got map[string]any
	json.Unmarshal(body, &got)
	if code != http.StatusAccepted || got["id"] != id || got["state"] != "deleting" {
		t.Errorf("answered %d %s, want 202 deleting", code, body)
	}
	still := func() bool {
		pending, err := f.store.PendingDeleteForAccount(context.Background(), "acc-1", id)
		if err != nil {
			t.Fatal(err)
		}
		return pending
	}
	next := func(at int64) {
		clock.to(accT0 + at)
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	next(120)
	if n := g.count("", http.MethodDelete, id); !still() || n != 2 {
		t.Errorf("after a proxy's page: still queued %v, %d calls, want true and 2", still(), n)
	}
	g.worksBut("DELETE /api/sandbox/"+id, func(context.Context, string, string, string) (int, string, error) {
		return 404, `{"error":"sandbox not found"}`, nil
	})
	next(3600)
	if still() {
		t.Error("the provider knows no such sandbox, and the delete is still queued")
	}
}

func TestRuleAClientThatGoesAwayDoesNotTakeItsStopBack(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	release := make(chan struct{})
	var ended atomic.Int64
	g.worksBut("/stop", func(ctx context.Context, _, _, _ string) (int, string, error) {
		select {
		case <-release:
			ended.Store(1)
			return 200, `{}`, nil
		case <-ctx.Done():
			ended.Store(2)
			return 0, "", ErrRequestUnanswered
		}
	})
	srv := httptest.NewServer(f.br.Handler())
	defer srv.Close()
	clock.to(accT0 + 150)
	if _, _, err := f.accOver(t, srv, &http.Client{Timeout: 500 * time.Millisecond}, http.MethodPost, "/api/sandbox/"+id+"/stop"); err == nil {
		t.Fatal("the client was to give up after half a second")
	}
	time.Sleep(300 * time.Millisecond)
	if ended.Load() != 0 {
		t.Errorf("the call to the provider ended with the client (%d)", ended.Load())
	}
	clock.to(accT0 + 185)
	if answers, secs, _ := f.accReport(t, accT0+120, map[string]int64{id: 60}); answers[id].Reason != "stop_asked" || secs[id] != 30 {
		t.Errorf("the client is gone, the stop: %+v, %d s charged", answers[id], secs[id])
	}
	close(release)
	time.Sleep(200 * time.Millisecond)
	if ended.Load() != 1 {
		t.Errorf("the provider never got to answer (%d)", ended.Load())
	}
}

func TestRuleWhichAnswersMoveACreateOn(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		err    error
		moves  bool
	}{
		{"400 no room", 400, `{"error":"No available runners"}`, nil, true},
		{"401", 401, `{"error":"appauth"}`, nil, true},
		{"402", 402, `{"error":"x"}`, nil, true},
		{"403", 403, `{"error":"suspended"}`, nil, true},
		{"404", 404, `{"error":"no such snapshot"}`, nil, true},
		{"409 price", 409, `{"error":"rate_mismatch"}`, nil, true},
		{"422", 422, `{"error":"x"}`, nil, true},
		{"429", 429, `{"error":"slow down"}`, nil, true},
		{"503", 503, `{"error":"no room"}`, nil, true},
		{"unsent", 0, ``, ErrRequestUnsent, true},
		{"409 name", 409, `{"error":"a sandbox of this name exists"}`, nil, false},
		{"500", 500, `{"error":"x"}`, nil, false},
		{"502", 502, `<html>`, nil, false},
		{"504", 504, ``, nil, false},
		{"unanswered", 0, ``, ErrRequestUnanswered, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, g, _ := accFixture(t)
			first := func(_ context.Context, app, _, _ string) (int, string, error) {
				if app == "prov-1" {
					return c.status, c.body, c.err
				}
				return 200, `{"id":"sbx-two","cpu":2,"memory":4,"disk":10,"state":"started"}`, nil
			}
			g.worksBut("POST /api/sandbox", first)
			rec := f.create(t, nil)
			var got map[string]any
			json.Unmarshal(rec.Body.Bytes(), &got)
			if c.moves {
				if rec.Code != 200 || got["provider_app_id"] != "prov-2" || g.creates() != "prov-1 prov-2" {
					t.Fatalf("%d %s after asking %s, want a sandbox at the next provider", rec.Code, rec.Body, g.creates())
				}
				return
			}
			if rec.Code < 400 || g.creates() != "prov-1" {
				t.Fatalf("%d %s after asking %s, want the create to end at the first provider", rec.Code, rec.Body, g.creates())
			}
			g.forget()
			f.create(t, nil)
			next := g.creates()
			if c.status == 409 && next != "prov-1" {
				t.Errorf("the next create asked %s, want the cheapest as usual", next)
			}
			if c.status != 409 && next != "prov-2" {
				t.Errorf("the next create asked %s, want the other provider first", next)
			}
		})
	}
}

func TestRuleWhatIsSaidWhenNobodyTakesACreate(t *testing.T) {
	type said struct {
		status int
		body   string
		err    error
	}
	for _, c := range []struct {
		name       string
		one, two   said
		want       int
		error, not string
		tried      int
	}{
		{"the first refusal about the request", said{400, `{"error":"publicPorts not served"}`, nil}, said{403, `{"error":"suspended"}`, nil}, 400, "publicPorts not served", "", 0},
		{"away, then a refusal", said{503, `{"error":"no room"}`, nil}, said{422, `{"error":"bad env"}`, nil}, 422, "bad env", "", 0},
		{"unsent, then a refusal", said{0, ``, ErrRequestUnsent}, said{400, `{"error":"bad env"}`, nil}, 400, "bad env", "", 0},
		{"a refused signature is not the user's", said{401, `{"error":"appauth: app is not trusted"}`, nil}, said{503, ``, nil}, 503, "create_failed", "appauth: app is not trusted\"}", 2},
		{"both away", said{503, ``, nil}, said{503, ``, nil}, 503, "create_failed", "", 2},
		{"a price changed, then a refusal", said{409, `{"error":"rate_mismatch"}`, nil}, said{400, `{"error":"bad env"}`, nil}, 409, "rate_mismatch", "", 2},
		{"a refusal, then a changed price", said{400, `{"error":"bad env"}`, nil}, said{409, `{"error":"rate_mismatch"}`, nil}, 409, "rate_mismatch", "", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, g, _ := accFixture(t)
			g.worksBut("POST /api/sandbox", func(_ context.Context, app, _, _ string) (int, string, error) {
				s := c.one
				if app == "prov-2" {
					s = c.two
				}
				return s.status, s.body, s.err
			})
			rec := f.create(t, nil)
			var got struct {
				Error string           `json:"error"`
				Tried []map[string]any `json:"tried"`
			}
			json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != c.want || got.Error != c.error || g.creates() != "prov-1 prov-2" {
				t.Errorf("%d %s after asking %s, want %d %s", rec.Code, rec.Body, g.creates(), c.want, c.error)
			}
			if c.tried > 0 && len(got.Tried) != c.tried {
				t.Errorf("tried = %v, want %d", got.Tried, c.tried)
			}
			open, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen, OrderPlacing)
			if err != nil || len(open) != 0 {
				t.Errorf("orders left behind: %v %v", open, err)
			}
			g.forget()
			rec = f.create(t, func(m map[string]any) { m["provider_app_id"] = "prov-1" })
			if g.creates() != "prov-1" || rec.Code == 200 {
				t.Errorf("a create that names its provider: %d after asking %s", rec.Code, g.creates())
			}
		})
	}
}

func TestRuleNoFurtherProviderAfterAMinute(t *testing.T) {
	for _, c := range []struct {
		name string
		took int64
		want string
	}{{"59 s", 59, "prov-1 prov-2"}, {"61 s", 61, "prov-1"}} {
		t.Run(c.name, func(t *testing.T) {
			f, g, clock := accFixture(t)
			g.worksBut("POST /api/sandbox", func(_ context.Context, app, _, _ string) (int, string, error) {
				if app == "prov-1" {
					clock.at.Add(c.took)
					return 400, `{"error":"No available runners"}`, nil
				}
				return 200, `{"id":"sbx-two","cpu":2,"memory":4,"disk":10,"state":"started"}`, nil
			})
			rec := f.create(t, nil)
			if g.creates() != c.want {
				t.Errorf("a first refusal after %d s: asked %s, want %s (answer %d %s)", c.took, g.creates(), c.want, rec.Code, rec.Body)
			}
		})
	}
}

func TestRuleOnlyTheAppStartsWhatItOrdered(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start", "stop", "delete")
	g, clock := accOn(f)
	code, body, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusOK {
		t.Fatalf("the app's create: %d %s", code, body)
	}
	id := "sbx-1"
	clock.to(accT0 + 60)
	asked := g.count("", http.MethodPost, "/start")
	code, body = f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil)
	var got map[string]any
	json.Unmarshal(body, &got)
	if code != http.StatusConflict || got["error"] != "ordered_by_app" || got["app_id"] != "attestor" {
		t.Errorf("a start by the account's key: %d %s, want 409 ordered_by_app", code, body)
	}
	if n := g.count("", http.MethodPost, "/start"); n != asked {
		t.Errorf("the refused start reached the provider")
	}
	if code, body = f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Errorf("a stop by the account's key: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+60) || e["ordered_by"] != "attestor" {
		t.Errorf("the entry says %v %v", e["stop_asked_at"], e["ordered_by"])
	}
	if code, body = f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusConflict {
		t.Errorf("a start by the account's key after its own stop: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+60) {
		t.Errorf("a refused start took the stop away: %v", e["stop_asked_at"])
	}
	path := "/api/sandbox/" + id
	if code, body = g2Call(t, f, http.MethodPost, path+"/start", nil, g2Sign(t, f, http.MethodPost, path+"/start", nil, appKey, "", nil)); code != http.StatusOK {
		t.Errorf("a start by the app: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != nil {
		t.Errorf("the app's start left the stop in force: %v", e["stop_asked_at"])
	}
	clock.to(accT0 + 90)
	if code, body = g2Call(t, f, http.MethodPost, path+"/stop", nil, g2Sign(t, f, http.MethodPost, path+"/stop", nil, appKey, "", nil)); code != http.StatusOK {
		t.Errorf("a stop by the app: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != float64(accT0+90) {
		t.Errorf("the app's stop: %v", e["stop_asked_at"])
	}
	if code, body = f.call(t, http.MethodPost, path+"/archive", nil, nil); code != http.StatusOK {
		t.Errorf("an archive by the account's key: %d %s", code, body)
	}
	if code, body = f.call(t, http.MethodDelete, path, nil, nil); code != http.StatusOK {
		t.Errorf("a delete by the account's key: %d %s", code, body)
	}
}

func TestRuleBothPricesStandEverywhere(t *testing.T) {
	f, _, _ := accFixture(t)
	adminKey, adminAddr := genAdminKey(t)
	f.br.AdminAddresses = append(f.br.AdminAddresses, adminAddr)
	rate := f.prov1.rate
	hourly := float64(appauth.HourlyCost(2, 4, 10, &rate))
	stopped := float64(appauth.HourlyCost(0, 0, 10, &rate))
	if stopped <= 0 || stopped >= hourly {
		t.Fatalf("the fixture's prices: %v %v", hourly, stopped)
	}
	check := func(where string, e map[string]any) {
		t.Helper()
		if e["hourly_micros"] != hourly || e["stopped_hourly_micros"] != stopped {
			t.Errorf("%s: %v an hour, %v stopped; want %v and %v", where, e["hourly_micros"], e["stopped_hourly_micros"], hourly, stopped)
		}
	}
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	var made map[string]any
	json.Unmarshal(body, &made)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	check("create", made)
	check("list and get", f.accEntry(t, made["id"].(string)))
	_, body = f.call(t, http.MethodGet, "/v1/account", nil, nil)
	var acc struct {
		Sandboxes []map[string]any `json:"sandboxes"`
	}
	json.Unmarshal(body, &acc)
	if len(acc.Sandboxes) != 1 {
		t.Fatalf("account: %s", body)
	}
	check("account", acc.Sandboxes[0])
	snapshot := func(where string, raw []byte, list string) {
		t.Helper()
		var all map[string]json.RawMessage
		json.Unmarshal(raw, &all)
		var providers []struct {
			AppID     string           `json:"app_id"`
			Snapshots []map[string]any `json:"snapshots"`
		}
		json.Unmarshal(all[list], &providers)
		for _, p := range providers {
			if p.AppID == "prov-1" && len(p.Snapshots) == 1 {
				check(where, p.Snapshots[0])
				return
			}
		}
		t.Errorf("%s does not show prov-1's snapshot: %.300s", where, raw)
	}
	_, body = f.call(t, http.MethodGet, "/v1/listings", nil, map[string]string{})
	snapshot("listings", body, "listings")
	_, body = f.call(t, http.MethodGet, "/v1/admin/providers", nil, f.signUserReq(t, http.MethodGet, "/v1/admin/providers", []byte{}, adminKey))
	snapshot("the admin's list", body, "providers")
}

func TestRuleWhyTheBrokerHadItStopped(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	verdict := "acc-1/pr-1/" + f.addr
	serves := f.accounts.verdicts[verdict]
	clock.to(accT0 + 65)
	f.accReport(t, accT0, map[string]int64{id: 60})
	set := func(serve bool, reason string, at int64) {
		if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
			Serve: serve, Reason: reason, RefreshedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	set(false, "no_funds", accT0+100)
	clock.to(accT0 + 125)
	if answers, _, _ := f.accReport(t, accT0+60, map[string]int64{id: 60}); answers[id] != (ItemAnswer{Verdict: "stop", Reason: "no_funds"}) {
		t.Fatalf("no money: %+v", answers[id])
	}
	if e := f.accEntry(t, id); e["stop_reason"] != "no_funds" || e["stop_asked_at"] != nil {
		t.Errorf("stopped for want of money the entry says %v %v", e["stop_reason"], e["stop_asked_at"])
	}
	_, body := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	if !strings.Contains(string(body), `"stop_reason":"no_funds"`) {
		t.Errorf("the account does not say why: %s", body)
	}
	set(true, "", accT0+130)
	f.accounts.verdicts[verdict] = serves
	clock.to(accT0 + 185)
	f.accReport(t, accT0+120, map[string]int64{id: 0})
	if e := f.accEntry(t, id); e["stop_reason"] != "no_funds" {
		t.Errorf("money again but not started: the entry says %v, want the reason kept until the next start", e["stop_reason"])
	}
	g.worksBut("/start", func(context.Context, string, string, string) (int, string, error) { return 400, `{"error":"no"}`, nil })
	clock.to(accT0 + 190)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("a start the provider refuses: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_reason"] != "no_funds" {
		t.Errorf("after a refused start the entry says %v, want the reason it was stopped for", e["stop_reason"])
	}
	g.set(g.works)
	clock.to(accT0 + 200)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_reason"] != nil {
		t.Errorf("started again, the entry still says %v", e["stop_reason"])
	}
	clock.to(accT0 + 305)
	f.accReport(t, accT0+240, map[string]int64{id: 60})
	if e := f.accEntry(t, id); e["stop_reason"] != nil {
		t.Errorf("running, the entry says %v", e["stop_reason"])
	}
}

func TestRuleAPriceThatRisesByHalfIsReported(t *testing.T) {
	const kind = alert.Kind("provider_price_raised")
	rate := func(cpu int64) appauth.Rate { return appauth.Rate{CPUKSecMicros: cpu} }
	for _, c := range []struct {
		name     string
		from, to int64
		want     int
	}{
		{"by 49 in a hundred", 1000, 1490, 0},
		{"by half", 1000, 1500, 1},
		{"tenfold", 1000, 10000, 1},
		{"from nothing", 0, 1000, 1},
		{"down", 1500, 1000, 0},
		{"not at all", 1000, 1000, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newUserFixture(t)
			alerts := &recordingAlerter{}
			f.br.Alerter = alerts
			f.prov1.rate = rate(c.from)
			f.addListings()
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
			if n := len(alerts.ofKind(kind)); n != 0 {
				t.Fatalf("%d alerts before the price moved: %+v", n, alerts.ofKind(kind))
			}
			f.prov1.rate = rate(c.to)
			for i := 0; i < 3; i++ {
				if err := f.br.RefreshListings(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			got := alerts.ofKind(kind)
			if len(got) != c.want {
				t.Fatalf("%d alerts, want %d: %+v", len(got), c.want, got)
			}
			if c.want > 0 && !strings.Contains(fmt.Sprint(got[0].details, got[0].message), "prov-1") {
				t.Errorf("the alert does not name the provider: %+v", got[0])
			}
			l, err := f.store.GetListing(context.Background(), "prov-1")
			if err != nil || l.Rate != rate(c.to) {
				t.Errorf("the new price was not taken over: %+v %v", l, err)
			}
		})
	}
	t.Run("a new snapshot is no change", func(t *testing.T) {
		f := newUserFixture(t)
		alerts := &recordingAlerter{}
		f.br.Alerter = alerts
		f.addListings()
		f.prov1.snapshots.Store(`[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10},{"name":"large","state":"active","cpu":16,"mem":64,"disk":100}]`)
		if err := f.br.RefreshListings(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := len(alerts.ofKind(kind)); n != 0 {
			t.Errorf("%d alerts for a new, larger snapshot", n)
		}
	})
	t.Run("a snapshot that grows costs more", func(t *testing.T) {
		f := newUserFixture(t)
		alerts := &recordingAlerter{}
		f.br.Alerter = alerts
		f.addListings()
		f.prov1.snapshots.Store(`[{"name":"agentdna-base","state":"active","cpu":8,"mem":16,"disk":10}]`)
		if err := f.br.RefreshListings(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := len(alerts.ofKind(kind)); n != 1 {
			t.Errorf("%d alerts for a snapshot of the same name that costs four times as much, want 1", n)
		}
	})
}

func TestRuleHowOldAMinuteMayBe(t *testing.T) {
	const minute = int64(60)
	for _, c := range []struct {
		age  int64
		want int
	}{{61 * minute, 200}, {6*60*minute + 9*minute, 200}, {6*60*minute + 10*minute, 200}, {6*60*minute + 11*minute, 400}} {
		f, _, _ := accFixture(t)
		id := f.accCreate(t)
		for _, q := range []string{`UPDATE listings SET first_listed_at=1`, `UPDATE orders SET created_at=1700000000, opened_at=1700000000`} {
			if _, err := f.store.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		order, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
		if err != nil || len(order) != 1 {
			t.Fatal(order, err)
		}
		start := accT0 - c.age
		raw, _ := json.Marshal(map[string]any{"window_start": start, "window_end": start + 60, "items": []map[string]any{{
			"sandbox_id": id, "order_id": order[0].ID, "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false}}})
		code, body, _, billed, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
		if err != nil || code != c.want || (code == 200 && len(billed) == 0) {
			t.Errorf("a minute of %d min ago: %d %s, %d items charged, %v; want %d", c.age/60, code, body, len(billed), err, c.want)
		}
	}
}

func TestRuleStopsAndStartsAtOnceLeaveOneClearState(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	var wg sync.WaitGroup
	var bad, gaveWay atomic.Int64
	for i := 0; i < 24; i++ {
		verb := "/stop"
		if i%2 == 0 {
			verb = "/start"
		}
		hdr := f.signUserReq(t, http.MethodPost, "/api/sandbox/"+id+verb, []byte{}, f.key)
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+verb, []byte{}, hdr); {
			case code == 409 && verb == "/start" && strings.Contains(string(body), `"stopped_since"`):
				gaveWay.Add(1)
			case code != 200 && code != 202:
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Errorf("%d of 24 requests failed", bad.Load())
	}
	t.Logf("%d of 12 starts gave way to a stop that came after them", gaveWay.Load())
	stopped := f.accEntry(t, id)["stop_asked_at"] != nil
	clock.to(accT0 + 185)
	answers, secs, _ := f.accReport(t, accT0+120, map[string]int64{id: 60})
	if stopped && (answers[id].Reason != "stop_asked" || secs[id] != 0) || !stopped && (answers[id].Verdict != "continue" || secs[id] != 60) {
		t.Errorf("the entry says stopped=%v, the report %+v with %d s charged", stopped, answers[id], secs[id])
	}
}

var _ = errors.Is

func TestRuleNoMoneyIsSaidBeforeTheAskedStop(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		Serve: false, Reason: "no_funds", RefreshedAt: accT0 + 100}); err != nil {
		t.Fatal(err)
	}
	clock.to(accT0 + 90)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	clock.to(accT0 + 125)
	for _, run := range []int64{60, 0} {
		if answers, _, _ := f.accReport(t, accT0+60-run, map[string]int64{id: run}); answers[id] != (ItemAnswer{Verdict: "stop", Reason: "no_funds"}) {
			t.Errorf("no money and a stop asked for, %d s run: %+v, want stop/no_funds", run, answers[id])
		}
	}
	if e := f.accEntry(t, id); e["stop_reason"] != "no_funds" {
		t.Errorf("the entry says %v", e["stop_reason"])
	}
}

func TestRuleOneSilentStopHoldsUpNoOther(t *testing.T) {
	f, g, clock := accFixture(t)
	first, second := f.accCreate(t), f.accCreate(t)
	release := make(chan struct{})
	defer close(release)
	g.worksBut("/stop", func(ctx context.Context, _, _, path string) (int, string, error) {
		if strings.Contains(path, first) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return 0, "", ErrRequestUnanswered
		}
		return 200, `{}`, nil
	})
	clock.to(accT0 + 30)
	silent := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+first+"/stop", nil, nil)
		silent <- code
	}()
	for until := time.Now().Add(3 * time.Second); g.count("", http.MethodPost, "/stop") == 0 && time.Now().Before(until); {
		time.Sleep(5 * time.Millisecond)
	}
	begun := time.Now()
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+second+"/stop", nil, nil); code != http.StatusOK || time.Since(begun) > 3*time.Second {
		t.Errorf("a stop beside one that hangs: %d %s after %s", code, body, time.Since(begun))
	}
	if n := g.count("", http.MethodPost, second+"/stop"); n != 1 {
		t.Errorf("the provider was asked %d times for the second sandbox", n)
	}
	if code := <-silent; code != http.StatusAccepted {
		t.Errorf("the stop that hangs was answered %d", code)
	}
}

func TestRuleAStartEndsAStopAlsoWhenTheClockWentBack(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	clock.to(accT0 + 100)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	clock.to(accT0 + 70)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	if e := f.accEntry(t, id); e["stop_asked_at"] != nil {
		t.Errorf("started again, the entry says stop_asked_at %v", e["stop_asked_at"])
	}
	clock.to(accT0 + 245)
	if answers, secs, _ := f.accReport(t, accT0+180, map[string]int64{id: 60}); answers[id].Verdict != "continue" || secs[id] != 60 {
		t.Errorf("a minute after the start: %+v, %d s charged", answers[id], secs[id])
	}
}

func TestRuleAStopBeforeTheFirstReportFreesTheMoney(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	_, clock := accOn(f)
	f.n1SetServeLeft(n1Cost10(t, f.prov1.rate))
	id := f.accCreate(t)
	if code, _ := f.createOne(t); code != http.StatusForbidden {
		t.Fatalf("money for one, one runs: a second create answered %d", code)
	}
	clock.to(accT0 + 20)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	if code, second := f.createOne(t); code != http.StatusOK {
		t.Errorf("stopped before any report: a second create answered %d %s", code, second)
	}
}

func TestRuleAReasonFromBeforeTheStartDoesNotComeBack(t *testing.T) {
	f, _, clock := accFixture(t)
	id := f.accCreate(t)
	key := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr}
	clock.to(accT0 + 600)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	key.Serve, key.Reason, key.RefreshedAt = false, "no_funds", accT0+601
	if err := f.store.SetTripleVerdict(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	clock.to(accT0 + 610)
	f.accReport(t, accT0+120, map[string]int64{id: 60})
	if e := f.accEntry(t, id); e["stop_reason"] != nil {
		t.Errorf("a minute from long before the start gave the reason %v", e["stop_reason"])
	}
	clock.to(accT0 + 725)
	f.accReport(t, accT0+660, map[string]int64{id: 60})
	if e := f.accEntry(t, id); e["stop_reason"] != "no_funds" {
		t.Errorf("a minute after the start gave the reason %v, want no_funds", e["stop_reason"])
	}
}

func TestRuleAStopAfterOneThatHungAsksTheProviderAgain(t *testing.T) {
	f, g, clock := accFixture(t)
	id := f.accCreate(t)
	for i := 1; i <= 3; i++ {
		clock.to(accT0 + int64(i)*100)
		if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
			t.Fatalf("stop %d: %d %s", i, code, body)
		}
		if n := g.count("", http.MethodPost, "/stop"); n != i {
			t.Fatalf("after %d stops the provider was asked %d times", i, n)
		}
		if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusOK {
			t.Fatalf("start %d: %d %s", i, code, body)
		}
	}
}
