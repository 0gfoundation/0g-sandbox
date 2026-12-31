package accounthttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func entriesNamed(names ...string) []acctbroker.VerdictEntry {
	out := make([]acctbroker.VerdictEntry, len(names))
	for i, n := range names {
		out[i] = acctbroker.VerdictEntry{AccountID: "a-" + n, PrincipalID: "p-" + n, KeyID: "k-" + n}
	}
	return out
}

func TestVerdictsAnswerEveryEntryInItsPlace(t *testing.T) {
	key := testKey(t)
	var asked struct {
		Entries []wireEntry `json:"entries"`
	}
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/verdicts" {
			t.Errorf("asked %s %s", r.Method, r.URL.RequestURI())
		}
		if err := json.Unmarshal(body, &asked); err != nil {
			t.Error(err)
		}
		w.Write([]byte(`{"cursor":77,"verdicts":[
			{"account_id":"a-1","principal_id":"p-1","key_id":"k-1","verdict":"serve","payer_id":"a-9","scopes":{"payer":{"id":"a-9","left_micros":5}}},
			{"account_id":"a-2","principal_id":"p-2","key_id":"k-2","error":"not_found"},
			{"account_id":"a-3","principal_id":"p-3","key_id":"k-3","verdict":"perhaps"},
			{"account_id":"a-4","principal_id":"p-4","key_id":"k-4","verdict":"stop","reason":"no_funds","payer_id":"a-4"}]}`))
	})
	c := newTestClient(t, srv.URL, key)
	out, err := c.Verdicts(context.Background(), entriesNamed("1", "2", "3", "4"))
	if err != nil {
		t.Fatal(err)
	}
	if len(asked.Entries) != 4 || asked.Entries[2] != (wireEntry{AccountID: "a-3", PrincipalID: "p-3", KeyID: "k-3"}) {
		t.Errorf("the entries went out as %+v", asked.Entries)
	}
	if v := out[0].Verdict; out[0].Err != nil || !v.Serve || v.PayerID != "a-9" || v.Cursor != 77 || len(v.Scopes) != 1 || *v.Scopes[0].LeftMicros != 5 {
		t.Errorf("the first entry: %+v", out[0])
	}
	if out[1].Err == nil || !strings.Contains(out[1].Err.Error(), "not_found") {
		t.Errorf("an entry nobody knows: %+v", out[1])
	}
	if !errors.Is(out[2].Err, errUnknownVerdict) {
		t.Errorf("a word nobody knows: %+v", out[2])
	}
	if v := out[3].Verdict; out[3].Err != nil || v.Serve || v.Reason != "no_funds" || v.Cursor != 77 {
		t.Errorf("the last entry: %+v", out[3])
	}
}

func TestVerdictsThatDoNotFitTheQuestionAreAnErrorOfTheCall(t *testing.T) {
	one := `{"account_id":"a-1","principal_id":"p-1","key_id":"k-1","verdict":"serve","payer_id":"a-1"}`
	two := `{"account_id":"a-2","principal_id":"p-2","key_id":"k-2","verdict":"serve","payer_id":"a-2"}`
	for name, list := range map[string]string{"one too few": one, "one too many": one + "," + two + "," + two, "in another order": two + "," + one} {
		key := testKey(t)
		srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
			fmt.Fprintf(w, `{"cursor":1,"verdicts":[%s]}`, list)
		})
		if out, err := newTestClient(t, srv.URL, key).Verdicts(context.Background(), entriesNamed("1", "2")); !errors.Is(err, ErrMalformedAnswer) {
			t.Errorf("%s: %+v, %v", name, out, err)
		}
	}
}

func TestVerdictsTakeOneToAHundredEntries(t *testing.T) {
	key := testKey(t)
	calls := 0
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) { calls++ })
	c := newTestClient(t, srv.URL, key)
	for _, n := range []int{0, acctbroker.VerdictsAtOnce + 1} {
		if _, err := c.Verdicts(context.Background(), make([]acctbroker.VerdictEntry, n)); err == nil || calls != 0 {
			t.Errorf("%d entries: %v, %d calls", n, err, calls)
		}
	}
}

func TestOnlyWhatWasReadAndRefusedIsErrRefused(t *testing.T) {
	for status, refused := range map[int]bool{400: true, 413: true, 422: true, 401: false, 403: false, 404: false, 408: false, 409: false, 429: false, 500: false, 503: false} {
		key := testKey(t)
		srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) { respondError(w, status, "x", "y") })
		_, err := newTestClient(t, srv.URL, key).Verdicts(context.Background(), entriesNamed("1"))
		if err == nil || errors.Is(err, acctbroker.ErrRefused) != refused {
			t.Errorf("%d: %v, refused %v", status, err, errors.Is(err, acctbroker.ErrRefused))
		}
	}
}
