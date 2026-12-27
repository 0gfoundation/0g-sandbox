package accounthttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

const (
	keyAccountID    = "0193a8f0-6c1e-7a00-8000-00000000000a"
	keyPrincipalID  = "0193a8f0-6c1e-7a00-8000-00000000000c"
	keyKeyID        = "0193a8f0-6c1e-7a00-8000-00000000000b"
	payerAccountID  = "0193a8f0-6c1e-7a00-8000-00000000000e"
	sponsorID       = "0193a8f0-6c1e-7a00-8000-00000000000f"
	mixedCaseWallet = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
)

func answer(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestLookupKeyAnswersEveryField(t *testing.T) {
	key := testKey(t)
	var path string
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		path = r.URL.Path
		w.Write(answer(t, "key.json"))
	})
	c := newTestClient(t, srv.URL, key)
	got, err := c.LookupKey(context.Background(), mixedCaseWallet)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/keys/"+strings.ToLower(mixedCaseWallet) {
		t.Fatalf("the lookup went to %s, want the lower-case address", path)
	}
	want := acctbroker.Key{
		AccountID:   keyAccountID,
		PrincipalID: keyPrincipalID,
		KeyID:       keyKeyID,
		Role:        "owner",
		Products:    []string{"storage"},
		ExpiresAt:   0,
		Suspended:   false,
		Cursor:      4711,
	}
	if got.AccountID != want.AccountID || got.PrincipalID != want.PrincipalID || got.KeyID != want.KeyID ||
		got.Role != want.Role || got.ExpiresAt != want.ExpiresAt || got.Suspended != want.Suspended ||
		got.Cursor != want.Cursor {
		t.Fatalf("the key came back as %+v", got)
	}
	if len(got.Products) != 1 || got.Products[0] != "storage" {
		t.Fatalf("the key's products came back as %v", got.Products)
	}
	if got.Verdict == nil {
		t.Fatal("the lookup brought no verdict")
	}
	v := got.Verdict
	if v.AccountID != keyAccountID || v.PrincipalID != keyPrincipalID || v.KeyID != keyKeyID {
		t.Fatalf("the verdict names %+v", v)
	}
	if !v.Serve || v.Reason != "" || v.ResetsAt != 0 {
		t.Fatalf("the verdict is %+v", v)
	}
	if v.PayerID != keyAccountID {
		t.Fatalf("the verdict's payer is %q", v.PayerID)
	}
	if v.Cursor != 4711 {
		t.Fatalf("the verdict's cursor is %d", v.Cursor)
	}
	wantScopes := []acctbroker.Scope{
		{Kind: "payer", ID: keyAccountID, LeftMicros: ptrInt64(12500000)},
		{Kind: "account", ID: keyAccountID, LeftMicros: nil},
		{Kind: "principal", ID: keyPrincipalID, LeftMicros: nil},
		{Kind: "key", ID: keyKeyID, LeftMicros: ptrInt64(400000)},
	}
	if len(v.Scopes) != len(wantScopes) {
		t.Fatalf("the verdict has %d scopes: %+v", len(v.Scopes), v.Scopes)
	}
	for i, s := range v.Scopes {
		if s.Kind != wantScopes[i].Kind || s.ID != wantScopes[i].ID ||
			!sameLeft(s.LeftMicros, wantScopes[i].LeftMicros) {
			t.Fatalf("scope %d is %+v, want %+v", i, s, wantScopes[i])
		}
	}
}

func ptrInt64(n int64) *int64 { return &n }

func sameLeft(a, b *int64) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return *a == *b
}

func itoa64(n int64) string { return fmt.Sprintf("%d", n) }

func TestLookupKeyRefusesWhatIsNoAddress(t *testing.T) {
	key := testKey(t)
	var calls int
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls++
		w.Write(answer(t, "key.json"))
	})
	c := newTestClient(t, srv.URL, key)
	for _, bad := range []string{"", "0x123", "not-an-address", "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAe"} {
		if _, err := c.LookupKey(context.Background(), bad); err == nil {
			t.Errorf("LookupKey(%q) passed", bad)
		}
	}
	if calls != 0 {
		t.Fatalf("the client sent %d requests for addresses that are none", calls)
	}
}

func TestLookupKeyOfAnUnknownWallet(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		respondError(w, 404, "not_found", "no key of that address for this product")
	})
	c := newTestClient(t, srv.URL, key)
	_, err := c.LookupKey(context.Background(), mixedCaseWallet)
	if !errors.Is(err, acctbroker.ErrKeyUnknown) {
		t.Fatalf("an unknown wallet came back as %v", err)
	}
}

func TestAProxys404IsNotAnUnknownKey(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(404)
		w.Write([]byte("<html>404 not found</html>"))
	})
	c := newTestClient(t, srv.URL, key)
	_, err := c.LookupKey(context.Background(), mixedCaseWallet)
	if err == nil {
		t.Fatal("a proxy's 404 passed")
	}
	if errors.Is(err, acctbroker.ErrKeyUnknown) {
		t.Fatalf("a proxy's 404 was told as an unknown key: %v", err)
	}
}

func TestLookupKeyRefusesAnAnswerWithoutItsIds(t *testing.T) {
	for _, field := range []string{"key", "account", "principal"} {
		t.Run("without "+field, func(t *testing.T) {
			key := testKey(t)
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
				w.Write(withoutField(t, answer(t, "key.json"), field))
			})
			c := newTestClient(t, srv.URL, key)
			if _, err := c.LookupKey(context.Background(), mixedCaseWallet); err == nil {
				t.Fatalf("an answer without %s passed", field)
			}
		})
	}
}

func TestVerdictOfOneEntry(t *testing.T) {
	key := testKey(t)
	var sent map[string]any
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/v1/verdicts" {
			t.Errorf("the verdict went to %s", r.URL.Path)
		}
		json.Unmarshal(body, &sent)
		var whole struct {
			Verdicts []json.RawMessage `json:"verdicts"`
			Cursor   int64             `json:"cursor"`
		}
		json.Unmarshal(answer(t, "verdicts.json"), &whole)
		w.Write([]byte(`{"verdicts":[` + string(whole.Verdicts[0]) + `],"cursor":` +
			itoa64(whole.Cursor) + `}`))
	})
	c := newTestClient(t, srv.URL, key)
	v, err := c.Verdict(context.Background(), keyAccountID, keyPrincipalID, keyKeyID)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := sent["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("the client sent %d entries", len(entries))
	}
	entry, _ := entries[0].(map[string]any)
	if entry["account_id"] != keyAccountID || entry["principal_id"] != keyPrincipalID ||
		entry["key_id"] != keyKeyID {
		t.Fatalf("the client asked for %+v", entry)
	}
	if v.Serve || v.Reason != "key_budget" || v.ResetsAt != 1800086400 || v.PayerID != payerAccountID {
		t.Fatalf("the verdict came back as %+v", v)
	}
	if v.Cursor != 4713 {
		t.Fatalf("the verdict's cursor is %d", v.Cursor)
	}
	wantScopes := []acctbroker.Scope{
		{Kind: "payer", ID: payerAccountID, LeftMicros: ptrInt64(50000000)},
		{Kind: "sponsorship", ID: sponsorID, LeftMicros: ptrInt64(3000000)},
		{Kind: "account", ID: keyAccountID, LeftMicros: nil},
		{Kind: "principal", ID: keyPrincipalID, LeftMicros: nil},
		{Kind: "key", ID: keyKeyID, LeftMicros: ptrInt64(0)},
	}
	if len(v.Scopes) != len(wantScopes) {
		t.Fatalf("the verdict has %d scopes: %+v", len(v.Scopes), v.Scopes)
	}
	for i, s := range v.Scopes {
		if s.Kind != wantScopes[i].Kind || s.ID != wantScopes[i].ID ||
			!sameLeft(s.LeftMicros, wantScopes[i].LeftMicros) {
			t.Fatalf("scope %d is %+v, want %+v", i, s, wantScopes[i])
		}
	}
}

func TestVerdictOfSomebodyElseIsAnError(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Write([]byte(`{"verdicts":[{"account_id":"a","principal_id":"p","key_id":"k","verdict":"serve","payer_id":"a"}],"cursor":1}`))
	})
	c := newTestClient(t, srv.URL, key)
	if v, err := c.Verdict(context.Background(), "a", "p", "k"); err != nil || !v.Serve {
		t.Fatalf("the verdict that was asked for came back as %+v, %v", v, err)
	}
	for _, asked := range [][3]string{{"b", "p", "k"}, {"a", "q", "k"}, {"a", "p", "l"}} {
		if v, err := c.Verdict(context.Background(), asked[0], asked[1], asked[2]); !errors.Is(err, ErrMalformedAnswer) {
			t.Errorf("asked for %v, the verdict for another entry came back as %+v, %v", asked, v, err)
		}
	}
}

func TestVerdictOfAnUnknownEntryIsAnError(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Write([]byte(`{"verdicts":[{"account_id":"nope","principal_id":"","key_id":"","error":"not_found"}],"cursor":1}`))
	})
	c := newTestClient(t, srv.URL, key)
	if _, err := c.Verdict(context.Background(), "nope", "", ""); err == nil {
		t.Fatal("an unknown entry's verdict passed")
	}
}

func withoutField(t *testing.T, raw []byte, field string) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, field)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
