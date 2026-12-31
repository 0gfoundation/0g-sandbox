package acctbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"net/http"
)

func TestAR3MismatchAlertsOncePerProviderAndHour(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	for i := 0; i < 2; i++ {
		code, _ := ar3SealedCreate(t, f, false)
		if code != http.StatusConflict {
			t.Fatalf("create %d: code %d", i, code)
		}
	}
	if got := len(rec.ofKind(alertKindSealedImageMismatch)); got != 1 {
		t.Fatalf("alerts = %d after two mismatches", got)
	}
	later := f.br.Now().Add(2 * time.Hour)
	f.br.Now = func() time.Time { return later }
	code, _ := ar3SealedCreate(t, f, false)
	if code != http.StatusConflict {
		t.Fatalf("create after an hour: code %d", code)
	}
	if got := len(rec.ofKind(alertKindSealedImageMismatch)); got != 2 {
		t.Fatalf("alerts = %d after the hour passed", got)
	}
}

func TestD2PanicInADeleteWorkerCountsAsAnAttemptAndAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.ProviderGateway = r7bPanicGateway{}
	f.br.Now = func() time.Time { return time.Now() }
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-d2", ProviderAppID: "prov-1", SandboxID: "sbx-d2",
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-d2", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderOpen, CreatedAt: time.Now().Add(-time.Minute).Unix(), UpdatedAt: time.Now().Unix(),
		OpenedAt: time.Now().Add(-time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnqueueProviderDelete(context.Background(), "ord-d2", "prov-1", "sbx-d2", []byte(`{}`), time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	var row *ProviderDelete
	for i := range rows {
		if rows[i].OrderID == "ord-d2" {
			row = &rows[i]
		}
	}
	if row == nil {
		t.Fatal("the panicking delete was not kept for a retry")
	}
	if row.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (a recovered panic is a failed attempt)", row.Attempts)
	}
	if row.NextTryAt <= time.Now().Unix() {
		t.Fatalf("next try %d is not in the future", row.NextTryAt)
	}
	panics := rec.ofKind(alert.Kind("worker_panic"))
	if len(panics) != 1 {
		t.Fatalf("worker panic alerts = %d, want exactly 1 (%+v)", len(panics), rec.alerts)
	}
	if panics[0].severity != alert.SeverityCritical {
		t.Fatalf("worker panic alert severity %s, want critical", panics[0].severity)
	}
}

func TestD2PanicInAReaperChildIsRecoveredAndAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.ProviderGateway = r7bPanicGateway{}
	now := time.Now()
	f.br.Now = func() time.Time { return now }
	o := &Order{ID: "ord-d2r", ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "k-d2r", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderPlacing, CreatedAt: now.Add(-5 * time.Minute).Unix(), UpdatedAt: now.Unix()}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SavePlacingForward(context.Background(), "ord-d2r", "prov-1", []byte(`{}`), []byte(`{}`), now.Add(-4*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatalf("a child panic escaped the reaper pass: %v", err)
	}
	panics := rec.ofKind(alert.Kind("worker_panic"))
	if len(panics) != 1 {
		t.Fatalf("worker panic alerts = %d, want exactly 1 (%+v)", len(panics), rec.alerts)
	}
}

func TestD2PanicInARefresherChildAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.ProviderGateway = r7bPanicGateway{}
	now := time.Now()
	f.br.Now = func() time.Time { return now }
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-d2f", ProviderAppID: "prov-1",
		SandboxID: "sbx-d2f", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-d2f", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderOpen, CreatedAt: now.Add(-10 * time.Minute).Unix(),
		UpdatedAt: now.Add(-10 * time.Minute).Unix(), OpenedAt: now.Add(-10 * time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-d2f",
		Serve: true, RefreshedAt: now.Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	f.br.Accounts = r7bPanicAccount{}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if panics := rec.ofKind(alert.Kind("worker_panic")); len(panics) != 1 {
		t.Fatalf("worker panic alerts = %d, want exactly 1 (%+v)", len(panics), rec.alerts)
	}
}

func TestCheckAlertsWaitsAndOtherApps(t *testing.T) {
	f := newE2Fixture(t)
	al := &e3Alerter{}
	f.br.SetAlerter(al)
	f.wired(t, "prov-wait", false)
	if _, body := f.post(t, "prov-wait", "https://prov-wait.example"); body["state"] != string(ListingPending) {
		t.Fatalf("answer %v", body)
	}
	if len(al.kinds) != 1 || al.kinds[0] != "provider_waits" {
		t.Fatalf("alerts %v, want one provider_waits", al.kinds)
	}
	f.post(t, "prov-wait", "https://prov-wait.example")
	if len(al.kinds) != 1 {
		t.Fatalf("a provider already waiting must not alert again: %v", al.kinds)
	}

	f.wired(t, "prov-other", false)
	e3Insert(t, f, "prov-other", func(l *Listing) { l.Admission = AdmissionAdmitted })
	f.code.per = map[string]appcode.Running{"prov-other": {Nodes: []appcode.Node{{
		Signer: "node-1", Others: []string{"side-app"},
		Starts: []appcode.Start{{
			At: 2, Result: "success", Proven: true, ComposeHash: e2ComposeHash,
			Images: map[string]string{"sandbox": "sha256:" + strings.Repeat("b", 64)},
		}},
	}}}}
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	kinds := al.kindsSoFar()
	found := 0
	for _, k := range kinds {
		if k == "provider_other_app" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("provider_other_app alerts %d (%v), want 1", found, kinds)
	}
}

func TestAnAlertIsNotHiddenBehindAnEarlierOne(t *testing.T) {
	w := newCheckWorld(t)
	alerter, told := realAlerter(t)
	w.br.Alerter = alerter
	w.provider(t, "prov-1", AdmissionAdmitted)
	check := func(running appcode.Running) {
		w.code.running = running
		w.now.Add(60)
		w.br.checkNow(context.Background(), "prov-1", "")
	}
	started := func(apps ...string) appcode.Running {
		r := e2RunningGood()
		r.Nodes[0].Others = apps
		return r
	}
	check(started("node-exporter"))
	check(started("node-exporter", "socket-reader"))
	if n := len(told(alert.KindProviderOtherApp)); n != 2 {
		t.Errorf("%d alerts for two other apps, one a minute after the other", n)
	}
	w.web.infos["https://prov-1.example"] = nil
	for range suspendAfterFails {
		check(e2RunningGood())
	}
	w.web.infos["https://prov-1.example"] = goodInfo()
	check(e2RunningGood())
	for range 3 {
		check(e3WrongRunning())
		check(e2RunningGood())
	}
	if n := len(told(alert.KindListingSuspended)); n != 4 {
		t.Errorf("%d alerts for four pauses within an hour", n)
	}
}

func TestRefusedReportsAlertInTheThirdMinuteWithoutAnAcceptedOne(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	var later time.Duration
	f.br.Now = func() time.Time { return time.Now().Add(later) }
	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	refused := func(times int) {
		t.Helper()
		for range times {
			if code := f.postBadSignature(body); code != 401 {
				t.Fatalf("a bad signature answered %d, want 401", code)
			}
		}
	}
	check := func(when string, warnings, alerts int) {
		t.Helper()
		if got := logs.FilterMessageSnippet("refused").Len(); got != warnings {
			t.Fatalf("%s: %d warnings, want %d", when, got, warnings)
		}
		if got := rec.ofKind(alert.KindProviderReportsRefused); len(got) != alerts {
			t.Fatalf("%s: %d alerts, want %d", when, len(got), alerts)
		}
	}
	refused(20)
	check("twenty bad reports in one minute, which anybody can send in a provider's name", 1, 0)
	later += time.Minute
	refused(1)
	if code, _ := f.post(body); code != 200 {
		t.Fatalf("a good report answered %d, want 200", code)
	}
	later += time.Minute
	refused(20)
	check("the provider's own report came through in between", 3, 0)
	later += time.Minute
	refused(1)
	check("the second minute without an accepted report", 4, 0)
	later += time.Minute
	refused(1)
	check("the third minute without an accepted report", 5, 1)
	later += time.Minute
	refused(1)
	check("still refused", 6, 1)
	first := logs.FilterMessageSnippet("refused").All()[0].ContextMap()
	if first["status"] != int64(401) || first["app"] != "prov-1" {
		t.Fatalf("the warning does not name the app id and the status: %v", first)
	}
	details := rec.ofKind(alert.KindProviderReportsRefused)[0].Details
	if details["app"] != "prov-1" || details["error"] == nil {
		t.Fatalf("the alert does not name the app id and the error: %v", details)
	}
}

func TestK6DeleteGivesUpAfterADayAndAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-g", "prov-1", "sbx-g", []byte(`{}`), cl.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.prov1.failMode = "delete_503"
	for i := 0; i < 30; i++ {
		cl.advance(90 * time.Minute)
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.ofKind(alert.KindProviderDeleteGaveUp)) == 0 {
		t.Fatal("no alert after 24h of failed deletes")
	}
	if rows := k6DeleteRows(t, f.br); len(rows) != 0 {
		t.Fatalf("an alerted row stayed due: %+v", rows)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got < 2 {
		t.Fatalf("the worker kept calling a gave-up row but only saw %d deletes", got)
	}
}
