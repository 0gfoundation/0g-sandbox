package web

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const dashboardCardDriver = `
globalThis.document = {
  createElement: () => ({ className: '', textContent: '', children: [], appendChild(c){ this.children.push(c); } }),
};
function makeCard() {
  const cells = {};
  for (const id of ['acctBroker','acctStatus','acctPrices','acctRegion','acctPayout']) {
    cells[id] = { textContent: '', children: [], appendChild(c){ this.children.push(c); }, replaceChildren(){ this.children = []; } };
  }
  return {
    style: { display: 'unset' },
    cells,
    querySelector(sel) { return cells[sel.replace('#','')]; },
  };
}
const src = require('fs').readFileSync(process.argv[2], 'utf8');
eval(src.match(/^function shortAddr.*$/m)[0]);
const start = src.indexOf('/*ACCOUNT-CARD-START*/');
const end = src.indexOf('/*ACCOUNT-CARD-END*/');
if (start < 0 || end < 0) { console.error('account card script not found'); process.exit(2); }
eval(src.slice(start, end + '/*ACCOUNT-CARD-END*/'.length));
const now = 1700000000000;
function snapshot(card) {
  const status = card.cells.acctStatus;
  const badge = status.children[0] || {};
  const asOf = status.children[1] || {};
  return {
    display: card.style.display,
    broker: card.cells.acctBroker.textContent,
    badge: badge.textContent, badgeClass: badge.className,
    note: asOf.textContent, error: status.children.slice(2).map((c) => c.textContent).join(' | '),
    prices: card.cells.acctPrices.textContent,
    region: card.cells.acctRegion.textContent,
    payout: card.cells.acctPayout.textContent, payoutFull: card.cells.acctPayout.title,
  };
}
const answers = require('./' + process.argv[3]);
const out = [];
for (const info of answers.infos) {
  const card = makeCard();
  renderAccountCard(card, info, now);
  out.push({ name: answers.name, snapshot: snapshot(card) });
}
(async () => {
  const card = makeCard();
  for (const step of answers.reloads || []) {
    globalThis.fetch = async () => {
      if (step.down) throw new Error('down');
      return { ok: !step.status, status: step.status || 200, json: async () => step.info };
    };
    await refreshAccountCard(card, now + step.after * 1000);
    out.push({ name: 'reload', snapshot: snapshot(card) });
  }
  console.log(JSON.stringify({ cases: out }));
})();
`

type cardSnapshot struct {
	Display    string `json:"display"`
	Broker     string `json:"broker"`
	Badge      string `json:"badge"`
	BadgeClass string `json:"badgeClass"`
	Note       string `json:"note"`
	Error      string `json:"error"`
	Prices     string `json:"prices"`
	Region     string `json:"region"`
	Payout     string `json:"payout"`
	PayoutFull string `json:"payoutFull"`
}

type cardCase struct {
	Name     string       `json:"name"`
	Snapshot cardSnapshot `json:"snapshot"`
}

func runCardDriver(t *testing.T, fixture string) []cardCase {
	t.Helper()
	dir := t.TempDir()
	html, err := os.ReadFile("dashboard.html")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dashboard.html"), html, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "driver.js"), []byte(dashboardCardDriver), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.json"), []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", filepath.Join(dir, "driver.js"), filepath.Join(dir, "dashboard.html"), "fixture.json")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node driver failed: %v: %s", err, ee.Stderr)
		}
		t.Fatalf("node is needed to run the dashboard's own card function: %v", err)
	}
	var result struct{ Cases []cardCase }
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("driver output: %v: %s", err, out)
	}
	return result.Cases
}

func TestDashboardAccountCardStatuses(t *testing.T) {
	fixture := `{
  "infos": [
    null,
    {"chain_id": 16602},
    {"account": {"broker_app_id": "the-broker", "rate": {"cpu_ksec_micros": 9000, "mem_gb_ksec_micros": 1250, "disk_gb_kmin_micros": 1000}, "region": "eu-west", "payout": "0xabcdef0000000000000000000000000000000001", "checkin": {"state": "", "note": "", "at": 0, "error": ""}}},
    {"account": {"broker_app_id": "the-broker", "checkin": {"state": "pending", "note": "", "at": 0, "error": ""}}},
    {"account": {"broker_app_id": "the-broker", "checkin": {"state": "listed", "note": "admitted by the admin", "at": 1699999760, "error": ""}}},
    {"account": {"broker_app_id": "the-broker", "checkin": {"state": "suspended", "note": "<b>paused</b>", "at": 1699999760, "error": ""}}},
    {"account": {"broker_app_id": "the-broker", "checkin": {"state": "stopped", "note": "", "at": 1699999760, "error": ""}}},
    {"account": {"broker_app_id": "the-broker", "checkin": {"state": "pending", "note": "", "at": 1699999760, "error": "the broker does not answer", "failed_at": 1699999880}}}
  ]
}`
	cases := runCardDriver(t, fixture)
	byName := func(i int) cardSnapshot { return cases[i].Snapshot }
	if len(cases) != 8 {
		t.Fatalf("8 answers, got %d", len(cases))
	}
	if byName(0).Display != "none" || byName(1).Display != "none" {
		t.Errorf("without an account the card is hidden, got %q %q", byName(0).Display, byName(1).Display)
	}
	noAnswer := byName(2)
	if noAnswer.Display == "none" {
		t.Error("the card shows with an account")
	}
	if noAnswer.Broker != "the-broker" {
		t.Errorf("broker: got %q", noAnswer.Broker)
	}
	if noAnswer.Badge != "Not checked in yet" || !strings.Contains(noAnswer.BadgeClass, "gray") {
		t.Errorf("no answer yet: got %q %q", noAnswer.Badge, noAnswer.BadgeClass)
	}
	want := "$0.0324 per vCPU and hour\n$0.0045 per GB memory and hour\n$0.0438 per GB disk and month"
	if noAnswer.Prices != want {
		t.Errorf("prices: got %q want %q", noAnswer.Prices, want)
	}
	if noAnswer.Region != "eu-west" {
		t.Errorf("region: got %q", noAnswer.Region)
	}
	if noAnswer.Payout != "0xabcdef…000001" || noAnswer.PayoutFull != "0xabcdef0000000000000000000000000000000001" {
		t.Errorf("payout: got %q with the title %q", noAnswer.Payout, noAnswer.PayoutFull)
	}
	states := []struct {
		badge, cls, note string
	}{
		{"Waiting for the broker's admin", "orange", ""},
		{"Listed", "green", "admitted by the admin · as of 4 min ago"},
		{"Paused", "red", "<b>paused</b> · as of 4 min ago"},
		{"Stopped by the broker", "red", "as of 4 min ago"},
	}
	for i, want := range states {
		got := byName(3 + i)
		if got.Badge != want.badge || !strings.Contains(got.BadgeClass, want.cls) {
			t.Errorf("state %d: got %q %q, want %q %q", i, got.Badge, got.BadgeClass, want.badge, want.cls)
		}
		if got.Note != want.note {
			t.Errorf("state %d note: got %q want %q", i, got.Note, want.note)
		}
		if got.Error != "" {
			t.Errorf("state %d must have no error line, got %q", i, got.Error)
		}
	}
	failing := byName(7)
	if failing.Error != "The last check-in failed 2 min ago: the broker does not answer" {
		t.Errorf("error line: got %q", failing.Error)
	}
}

func TestDashboardAccountCardDefaults(t *testing.T) {
	card := runCardDriver(t, `{"infos": [
    {"account": {"broker_app_id": "b", "rate": {"cpu_ksec_micros": 0, "mem_gb_ksec_micros": 0, "disk_gb_kmin_micros": 0}, "checkin": {"state": "listed", "note": "", "at": 1699999760, "error": ""}}}
  ]}`)[0].Snapshot
	if card.Region != "not named" || card.Payout != "the app's owner" ||
		card.Prices != "$0.0000 per vCPU and hour\n$0.0000 per GB memory and hour\n$0.0000 per GB disk and month" {
		t.Errorf("%+v", card)
	}
}

func TestTheCardGrowsOldWhileTheProviderDoesNotAnswer(t *testing.T) {
	const silent = "This provider does not answer the page now. This is what it said last."
	info := func(state string, at int) string {
		return fmt.Sprintf(`{"account": {"broker_app_id": "b", "checkin": {"state": %q, "note": "", "at": %d, "error": ""}}}`, state, at)
	}
	cases := runCardDriver(t, `{"infos": [], "reloads": [
    {"after": 0, "down": true},
    {"after": 0, "info": `+info("listed", 1699999760)+`},
    {"after": 600, "down": true},
    {"after": 660, "status": 502},
    {"after": 720, "info": `+info("suspended", 1700000700)+`}
  ]}`)
	want := []cardSnapshot{
		{Display: "none"},
		{Badge: "Listed", Note: "as of 4 min ago"},
		{Badge: "Listed", Note: "as of 14 min ago", Error: silent},
		{Badge: "Listed", Note: "as of 15 min ago", Error: silent},
		{Badge: "Paused", Note: "as of just now"},
	}
	for i, w := range want {
		got := cases[i].Snapshot
		if got.Badge != w.Badge || got.Note != w.Note || got.Error != w.Error || (got.Display == "none") != (w.Display == "none") {
			t.Errorf("reload %d: %+v, want %+v", i, got, w)
		}
	}
}
