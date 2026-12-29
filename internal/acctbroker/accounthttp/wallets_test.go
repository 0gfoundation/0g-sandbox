package accounthttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

const (
	lowerWallet   = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"
	walletVerdict = `{"account_id":"` + keyAccountID + `","principal_id":"` + keyPrincipalID + `","key_id":"","wallet":"` + lowerWallet +
		`","product":"sandbox","verdict":"serve","payer_id":"` + keyAccountID + `","live_micros":19962609,"recurring_micros":0,` +
		`"allowance_micros":4990652,"scopes":{"payer":{"id":"` + keyAccountID + `","left_micros":4990652},"account":{"id":"` +
		keyAccountID + `"},"principal":{"id":"` + keyPrincipalID + `"}}}`
)

func walletAnswer(t *testing.T, status int, body string) (*Client, *[]string) {
	t.Helper()
	key := testKey(t)
	asked := &[]string{}
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, sent []byte) {
		*asked = append(*asked, r.Method+" "+r.URL.Path+" "+string(sent))
		w.WriteHeader(status)
		w.Write([]byte(body))
	})
	return newTestClient(t, srv.URL, key), asked
}

func TestTheUserBehindAWalletIsFoundByItsAddress(t *testing.T) {
	c, asked := walletAnswer(t, 200, `{"verdicts":[`+walletVerdict+`],"cursor":4711}`)
	got, err := c.LookupWallet(context.Background(), mixedCaseWallet)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{`POST /v1/verdicts {"entries":[{"wallet":"` + lowerWallet + `"}]}`}; !slices.Equal(*asked, want) {
		t.Fatalf("the client asked %q, want %q", *asked, want)
	}
	id := "wallet:" + keyAccountID + ":" + lowerWallet
	if got.AccountID != keyAccountID || got.PrincipalID != keyPrincipalID || got.KeyID != id || got.Role != "owner" ||
		!slices.Equal(got.Products, []string{"sandbox"}) || got.ExpiresAt != 0 || got.Suspended || got.Cursor != 4711 {
		t.Fatalf("the user came back as %+v", got)
	}
	v := got.Verdict
	if v == nil || !v.Serve || v.AccountID != keyAccountID || v.PrincipalID != keyPrincipalID || v.KeyID != id ||
		v.PayerID != keyAccountID || v.Cursor != 4711 {
		t.Fatalf("the verdict is %+v", v)
	}
	if !sameLeft(v.LiveMicros, ptrInt64(19962609)) || !sameLeft(v.Scopes[0].LeftMicros, ptrInt64(4990652)) {
		t.Fatalf("the verdict's money is %v and %+v", v.LiveMicros, v.Scopes)
	}
}

func TestWhatTheServiceSaysOfAWalletThatItDoesNotName(t *testing.T) {
	nobody := `{"account_id":"","principal_id":"","key_id":"","wallet":"` + lowerWallet + `","error":"not_found"}`
	for _, row := range []struct {
		name       string
		status     int
		body       string
		is, andNot error
	}{
		{"nobody signs in with it", 200, `{"verdicts":[` + nobody + `],"cursor":1}`, acctbroker.ErrKeyUnknown, acctbroker.ErrWalletsNotAnswered},
		{"we may not ask", 403, `{"error":{"code":"missing_scope","message":"no"}}`, acctbroker.ErrWalletsNotAnswered, acctbroker.ErrKeyUnknown},
		{"it names nobody by a wallet yet", 400, `{"error":{"code":"bad_request","message":"account_id is no id"}}`, acctbroker.ErrWalletsNotAnswered, acctbroker.ErrKeyUnknown},
	} {
		t.Run(row.name, func(t *testing.T) {
			c, _ := walletAnswer(t, row.status, row.body)
			got, err := c.LookupWallet(context.Background(), mixedCaseWallet)
			if row.is == acctbroker.ErrKeyUnknown && got.Cursor != 1 {
				t.Errorf("that nobody does came with the feed at %d", got.Cursor)
			}
			if !errors.Is(err, row.is) || errors.Is(err, row.andNot) {
				t.Fatalf("it came back as %v", err)
			}
		})
	}
	change := func(old, now string) string {
		if !strings.Contains(walletVerdict, old) {
			t.Fatalf("the verdict has no %s", old)
		}
		return `{"verdicts":[` + strings.Replace(walletVerdict, old, now, 1) + `],"cursor":1}`
	}
	for name, body := range map[string]string{
		"another wallet":         change(lowerWallet, "0x"+strings.Repeat("1", 40)),
		"no wallet":              change(`"wallet":"`+lowerWallet+`",`, ""),
		"a key":                  change(`"key_id":""`, `"key_id":"`+keyKeyID+`"`),
		"no account":             change(`"account_id":"`+keyAccountID+`"`, `"account_id":""`),
		"no principal":           change(`"principal_id":"`+keyPrincipalID+`"`, `"principal_id":""`),
		"another word":           change(`"verdict":"serve"`, `"verdict":"perhaps"`),
		"another error":          change(`"product":"sandbox"`, `"error":"unavailable"`),
		"no verdict":             `{"verdicts":[],"cursor":1}`,
		"two verdicts":           `{"verdicts":[` + walletVerdict + `,` + walletVerdict + `],"cursor":1}`,
		"another refusal of 403": "",
		"a service that is away": "",
	} {
		t.Run(name, func(t *testing.T) {
			status := 200
			switch name {
			case "another refusal of 403":
				status, body = 403, `{"error":{"code":"not_attested","message":"no"}}`
			case "a service that is away":
				status, body = 503, `{"error":{"code":"unavailable","message":"no"}}`
			}
			c, _ := walletAnswer(t, status, body)
			got, err := c.LookupWallet(context.Background(), mixedCaseWallet)
			if err == nil || errors.Is(err, acctbroker.ErrKeyUnknown) || errors.Is(err, acctbroker.ErrWalletsNotAnswered) {
				t.Fatalf("it came back as %+v, %v", got, err)
			}
		})
	}
	c, asked := walletAnswer(t, 200, `{}`)
	if _, err := c.LookupWallet(context.Background(), "0x12"); err == nil || len(*asked) != 0 {
		t.Fatalf("no address was asked for: %v, %q", err, *asked)
	}
}

// The account service has no id for a wallet that is no key: it is asked and told by the account and the principal.
func TestAWalletsVerdictsAndChargesGoByItsAccount(t *testing.T) {
	key := testKey(t)
	first, second := acctbroker.WalletKeyID(keyAccountID, mixedCaseWallet), acctbroker.WalletKeyID(keyAccountID, "0x"+strings.Repeat("2", 40))
	verdictOf := func(account, principal, keyID string) string {
		return `{"account_id":"` + account + `","principal_id":"` + principal + `","key_id":"` + keyID + `","verdict":"serve","payer_id":"` + account + `"}`
	}
	var entries []wireEntry
	var charged []exactWireItem
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		var sent struct {
			Entries []wireEntry     `json:"entries"`
			Items   []exactWireItem `json:"items"`
		}
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Error(err)
		}
		if r.URL.Path == "/v1/verdicts" {
			entries = sent.Entries
			w.Write([]byte(`{"verdicts":[` + verdictOf(keyAccountID, keyPrincipalID, "") + `,` + verdictOf(keyAccountID, keyPrincipalID, keyKeyID) + `,` +
				verdictOf(keyAccountID, keyPrincipalID, "") + `],"cursor":7}`))
			return
		}
		charged = sent.Items
		outcomes := make([]string, len(sent.Items))
		for i, it := range sent.Items {
			outcomes[i] = `{"event_id":"` + it.EventID + `","outcome":"applied"}`
		}
		w.Write([]byte(`{"outcomes":[` + strings.Join(outcomes, ",") + `],"verdicts":[` + verdictOf(keyAccountID, keyPrincipalID, "") + `,` +
			verdictOf(keyAccountID, keyPrincipalID, keyKeyID) + `,` + verdictOf(payerAccountID, keyPrincipalID, "") + `,` +
			verdictOf(keyAccountID, sponsorID, "") + `],"cursor":8}`))
	})
	c := newTestClient(t, srv.URL, key)

	ids := []string{first, keyKeyID, second}
	asked := make([]acctbroker.VerdictEntry, len(ids))
	for i, id := range ids {
		asked[i] = acctbroker.VerdictEntry{AccountID: keyAccountID, PrincipalID: keyPrincipalID, KeyID: id}
	}
	answers, err := c.Verdicts(context.Background(), asked)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if answers[i].Err != nil || answers[i].Verdict.KeyID != id || answers[i].Verdict.AccountID != keyAccountID {
			t.Errorf("the verdict of %s came back as %+v", id, answers[i])
		}
	}
	if len(entries) != 3 || entries[0].KeyID != "" || entries[1].KeyID != keyKeyID || entries[2].KeyID != "" ||
		entries[0].AccountID != keyAccountID || entries[0].PrincipalID != keyPrincipalID {
		t.Errorf("the client asked for %+v", entries)
	}

	items := fiveItems()
	items[0].KeyID, items[1].KeyID, items[2].KeyID = first, second, first
	items[4].AccountID, items[4].KeyID = payerAccountID, acctbroker.WalletKeyID(payerAccountID, mixedCaseWallet)
	_, verdicts, err := c.ReportUsage(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"", "", "", keyKeyID, ""} {
		if charged[i].KeyID != want || charged[i].AccountID != items[i].AccountID || charged[i].PrincipalID != keyPrincipalID {
			t.Errorf("item %d went out as %+v", i, charged[i])
		}
	}
	told := map[string]int{}
	for _, v := range verdicts {
		if v.KeyID != "" {
			told[v.AccountID+" "+v.KeyID]++
		}
	}
	for _, want := range []string{keyAccountID + " " + first, keyAccountID + " " + second, keyAccountID + " " + keyKeyID, payerAccountID + " " + items[4].KeyID} {
		if told[want] != 1 {
			t.Errorf("%s was told %d times: %v", want, told[want], told)
		}
	}
	if len(told) != 4 {
		t.Errorf("the verdicts name %v", told)
	}
}
