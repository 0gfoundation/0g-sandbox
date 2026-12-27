package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// afterTheLookup lets something happen once the next lookup's answer is made, before the broker has it.
func afterTheLookup(f *userFixture, happens func()) {
	f.accounts.lookupHook = func(address string) (Key, error) {
		answer := f.accounts.keys[address]
		f.accounts.lookupHook = nil
		happens()
		return answer, nil
	}
}

func (f *userFixture) revoke(t *testing.T, address, next string) {
	t.Helper()
	key := f.accounts.keys[address]
	if _, err := f.store.MoveFeedCursor(context.Background(), "7", next, f.br.Now().Unix(), false,
		[]AccountEvent{{Type: "key", KeyID: key.KeyID, AccountID: key.AccountID}}); err != nil {
		t.Fatal(err)
	}
	key.Suspended, key.Cursor = true, 8
	f.accounts.keys[address] = key
}

// An event about a key names nobody while the order that the key pays for is not there yet.
func TestAKeyRevokedWhileItsCreateIsUnderWayIsReadAgainAMinuteLater(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	key := f.accounts.keys[f.addr]
	key.Cursor = 7
	f.accounts.keys[f.addr] = key
	afterTheLookup(f, func() { f.revoke(t, f.addr, "8") })
	if code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil); code != http.StatusOK {
		t.Fatalf("the create whose lookup still said yes: %d %s", code, body)
	}
	wall.advance(time.Minute)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil || len(orders) != 1 {
		t.Fatalf("%d orders, %v", len(orders), err)
	}
	if v := d1UsageVerdict(t, f, &orders[0], wall.Now()); v != "stop" {
		t.Fatalf("a minute after the create the sandbox of the revoked key is told to %s", v)
	}
}

func TestAnAnswerOlderThanTheFeedLeavesItsKeyMarked(t *testing.T) {
	const now = 1800000000
	for _, tc := range []struct {
		name           string
		followed       string
		answer, marked int64
	}{
		{"nothing followed yet", "", 7, 0},
		{"the feed stands where the answer was read", "7", 7, 0},
		{"the answer is newer than what was followed", "7", 9, 0},
		{"an event came after the answer", "8", 7, now},
		{"numbers, not words", "10", 9, now},
		{"an answer without a place", "8", 0, now},
	} {
		state := KeyState{KeyID: "key-2", Usable: true, BegunAt: now - 1, Cursor: tc.answer}
		for name, takes := range map[string]func(f *usageFixture) error{
			"a create": func(f *usageFixture) error {
				order := openOrder("ord-9", "sbx-9", "prov-1", "acc-1", "pr-1", "key-2")
				order.State = OrderPlacing
				return f.store.PlaceOrder(context.Background(), order, now+300, now, []byte(`{}`), []byte(`{}`), state)
			},
			"a start": func(f *usageFixture) error {
				_, err := f.store.StartOrder(context.Background(), "ord-1", TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-2", Serve: true,
					RefreshedAt: now, WrittenAt: now}, state, "0xwallet-a", false, 0, now)
				return err
			},
		} {
			f, _ := p1Fixture(t)
			if tc.followed != "" {
				if _, err := f.store.MoveFeedCursor(context.Background(), "", tc.followed, now, false, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := takes(f); err != nil {
				t.Fatalf("%s, %s: %v", name, tc.name, err)
			}
			stored, known, err := f.store.StoredKeyState(context.Background(), "key-2")
			if err != nil || !known {
				t.Fatalf("%s, %s: nothing is stored about the key, %v", name, tc.name, err)
			}
			if stored.MarkedAt != tc.marked {
				t.Errorf("%s, %s: marked at %d, want %d", name, tc.name, stored.MarkedAt, tc.marked)
			}
		}
	}
}

// What a lookup said is as old as its call, also when the answer comes late.
func TestACreateAndAStartKeepWhenTheirLookupBegan(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	path, body := "/api/sandbox", createBody(f, nil)
	for _, name := range []string{"a create", "a start"} {
		begun := wall.Now().Unix()
		afterTheLookup(f, func() { wall.advance(40 * time.Second) })
		code, answer := f.call(t, http.MethodPost, path, body, nil)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, code, answer)
		}
		stored, _, err := f.store.StoredKeyState(context.Background(), f.accounts.keys[f.addr].KeyID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.BegunAt != begun || stored.WrittenAt < begun+40 {
			t.Errorf("%s: the lookup is kept as begun %d s and stored %d s after it began", name, stored.BegunAt-begun, stored.WrittenAt-begun)
		}
		var made struct {
			ID string `json:"id"`
		}
		json.Unmarshal(answer, &made)
		path, body = "/api/sandbox/"+made.ID+"/start", nil
		wall.advance(time.Minute)
	}
}

func TestThePageSaysThatNothingIsServedOnceWhatWaitsHasUsedUpTheMoney(t *testing.T) {
	for _, tc := range []struct {
		name, role, payer string
		scopes            []Scope
		waits             int64
		serve             bool
		reason            string
		left              any
	}{
		{"the payer of a sponsored account", "member", "acc-boss", []Scope{
			{Kind: "payer", ID: "acc-boss", LeftMicros: left(3000)}, {Kind: "account", ID: "acc-m", LeftMicros: left(500_000)},
		}, 3000, false, "no_funds", float64(497_000)},
		{"the payer of a sponsored account has one micro-dollar left", "member", "acc-boss", []Scope{
			{Kind: "payer", ID: "acc-boss", LeftMicros: left(3001)}, {Kind: "account", ID: "acc-m", LeftMicros: left(500_000)},
		}, 3000, true, "", float64(497_000)},
		{"the balance of an account that pays for itself", "owner", "acc-m", []Scope{
			{Kind: "payer", ID: "acc-m", LeftMicros: left(3000)},
		}, 5000, false, "no_funds", float64(0)},
		{"a member's own budget", "member", "acc-m", []Scope{
			{Kind: "payer", ID: "acc-m", LeftMicros: left(900_000)}, {Kind: "principal", ID: "pr-3", LeftMicros: left(2000)},
		}, 2000, false, "principal_budget", float64(0)},
		{"no limit at all", "owner", "acc-m", []Scope{{Kind: "account", ID: "acc-m"}}, 2000, true, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			k := p3AddKey(f, "acc-m", tc.payer, tc.role, tc.scopes...)
			if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-m", PrincipalID: "pr-3", KeyID: k.id, Serve: true,
				PayerID: tc.payer, Scopes: tc.scopes, RefreshedAt: 1800000000, WrittenAt: 1800000000}); err != nil {
				t.Fatal(err)
			}
			v1WaitingRow(t, f, "sbx-wait", "acc-m", "pr-3", k.id, tc.waits)
			code, page := p3AccountView(f, k)
			if code != http.StatusOK || page["serve"] != tc.serve || page["reason"] != tc.reason || page["left_micros"] != tc.left {
				t.Fatalf("the page: %d serve %v, reason %v, left %v; want %v %q %v", code, page["serve"], page["reason"], page["left_micros"], tc.serve, tc.reason, tc.left)
			}
		})
	}
}

func TestTheShortAnswerOfAnAppSaysItToo(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "account")
	v := f.accounts.verdicts["acc-1/pr-1/"+f.addr]
	v.Scopes = []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(80_000)}}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = v
	v1WaitingRow(t, f, "sbx-app", "acc-1", "pr-1", f.addr, 80_000)
	path := "/v1/account?on_behalf_of=" + f.addr
	code, raw := g2Call(t, f, http.MethodGet, path, nil, g2Sign(t, f, http.MethodGet, path, nil, appKey, "", nil))
	var answer map[string]any
	json.Unmarshal(raw, &answer)
	if code != http.StatusOK || answer["serve"] != false || answer["reason"] != "account_budget" {
		t.Fatalf("the short answer: %d %s", code, raw)
	}
}

func TestOneKeyWhoseLookupsFailTakesNoHourAwayFromTheFeed(t *testing.T) {
	f := newUnreachableFixture(t)
	f.follow(t)
	for _, step := range []struct {
		minute int
		down   bool
		want   int
	}{{58, false, 0}, {61, false, 1}, {62, true, 1}, {66, true, 1}, {68, true, 2}, {100, true, 2}, {122, true, 2}, {126, true, 2}, {130, true, 3}, {186, true, 3}, {192, true, 4}} {
		f.set(false, step.down)
		f.minute(t, step.minute)
		if n := f.told(); n != step.want {
			t.Fatalf("minute %d: %d alerts, want %d", step.minute, n, step.want)
		}
	}
}

func TestAnOutageThatTakesFeedAndLookupsIsToldOnceAnHour(t *testing.T) {
	f := newUnreachableFixture(t)
	f.set(false, true)
	f.follow(t)
	want := 0
	for m := 1; m <= 250; m++ {
		f.minute(t, m)
		if (m-6)%60 == 0 {
			want++
		}
		if n := f.told(); n != want {
			t.Fatalf("minute %d: %d alerts, want %d", m, n, want)
		}
	}
}

func TestThePassLeavesTheTurnOfTheHourToTheFeed(t *testing.T) {
	br := &Broker{}
	begun := time.Unix(1800000000, 0)
	if !br.feedMayTell(begun) {
		t.Fatal("the feed's first alert")
	}
	for _, after := range []time.Duration{time.Minute, 59 * time.Minute, time.Hour, time.Hour + 4*time.Minute} {
		if br.lookupsMayTell(begun.Add(after)) {
			t.Fatalf("%s after the feed's alert the pass tells the same outage", after)
		}
	}
	if br.feedMayTell(begun.Add(59 * time.Minute)) {
		t.Fatal("the feed tells it twice within its hour")
	}
	if !br.feedMayTell(begun.Add(time.Hour + 30*time.Second)) {
		t.Fatal("an hour later the feed says nothing")
	}
	if !br.lookupsMayTell(begun.Add(2*time.Hour + 6*time.Minute)) {
		t.Fatal("the feed is back and has told nothing for more than an hour, and the lookups that still fail say nothing")
	}
}

// Whoever changes one of these here changes it in the contract with the account service, too.
func TestTheLimitsAreThoseOfTheContract(t *testing.T) {
	for name, limit := range map[string]struct{ is, want time.Duration }{
		"a usage call":                           {reportCallTimeout, 15 * time.Second},
		"a verdict call":                         {verdictCallTime, 10 * time.Second},
		"a key lookup":                           {keyLookupLimit, 5 * time.Second},
		"a verdict is renewed":                   {verdictRefreshAge, 4 * time.Minute},
		"a key is looked up again":               {refreshReReadWindow, 5 * time.Minute},
		"the feed's pause after an empty answer": {feedPauseOnEmpty, time.Second},
		"the feed's first wait after a failure":  {feedFirstRetry, time.Second},
		"the feed's longest wait":                {feedRetryMax, 30 * time.Second},
		"a failing feed is told":                 {feedFailsAlertAfter, 5 * time.Minute},
		"a failing feed is told again":           {feedFailsAlertEvery, time.Hour},
		"failing lookups are told":               {lookupFailsAlertAfter, time.Hour},
		"charges may wait in silence":            {chargesWaitQuietly, 15 * time.Minute},
		"waiting charges are told again":         {chargesWaitingAlertEvery, time.Hour},
		"whoever has a last identity waits":      {knownWaitLimit, 2 * time.Second},
		"a lookup that failed rests":             {knownRetryEvery, 5 * time.Second},
	} {
		if limit.is != limit.want {
			t.Errorf("%s: %s, the contract says %s", name, limit.is, limit.want)
		}
	}
	for name, number := range map[string]struct{ is, want int }{
		"verdict calls at once":    {verdictCallsAtOnce, 4},
		"payers in a verdict call": {VerdictsAtOnce, 100},
		"payers looked up at once": {refreshMaxConcurrency, 8},
	} {
		if number.is != number.want {
			t.Errorf("%s: %d, the contract says %d", name, number.is, number.want)
		}
	}
}
