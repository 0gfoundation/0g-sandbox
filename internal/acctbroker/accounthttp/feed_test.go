package accounthttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func TestFeedMapsEveryKindOfEvent(t *testing.T) {
	key := testKey(t)
	var query string
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		query = r.URL.RawQuery
		w.Write(answer(t, "feed.json"))
	})
	c := newTestClient(t, srv.URL, key)
	events, next, err := c.Feed(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if query != "after=0&wait_ms=25000" {
		t.Fatalf("the feed was asked with %q", query)
	}
	if next != "4706" {
		t.Fatalf("the next cursor is %q", next)
	}
	want := []acctbroker.AccountEvent{
		{KeyID: keyKeyID, Type: "key"},
		{PrincipalID: keyPrincipalID, Type: "principal"},
		{AccountID: keyAccountID, Type: "account"},
		{Type: "product"},
		{AccountID: keyAccountID, Type: "verdict", Reason: "no_funds"},
		{AccountID: keyAccountID, Type: "suspension"},
	}
	if len(events) != len(want) {
		t.Fatalf("%d events came back: %+v", len(events), events)
	}
	for i, e := range events {
		if e != want[i] {
			t.Fatalf("event %d came back as %+v, want %+v", i, e, want[i])
		}
	}
}

func TestFeedPassesAnUnknownKindOn(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Write([]byte(`{"events":[{"seq":4701,"kind":"blob","id":"whatever","at":1800000001},
{"seq":4702,"kind":"verdict","id":"` + keyAccountID + `","at":1800000002,
"verdict":{"account_id":"` + keyAccountID + `","principal_id":"` + keyPrincipalID + `","key_id":"` +
			keyKeyID + `","product":"sandbox","verdict":"stop","reason":"pay_conflict","payer_id":"` +
			keyAccountID + `","scopes":{"payer":{"id":"` + keyAccountID + `"}}}}],"cursor":4702}`))
	})
	c := newTestClient(t, srv.URL, key)
	events, _, err := c.Feed(context.Background(), "4700")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("%d events came back", len(events))
	}
	if events[0] != (acctbroker.AccountEvent{Type: "blob"}) {
		t.Fatalf("the blob event came back as %+v", events[0])
	}
	if events[1] != (acctbroker.AccountEvent{AccountID: keyAccountID, PrincipalID: keyPrincipalID,
		KeyID: keyKeyID, Type: "verdict", Reason: "pay_conflict"}) {
		t.Fatalf("the verdict event came back as %+v", events[1])
	}
}

func TestFeedFromACursor(t *testing.T) {
	key := testKey(t)
	var asked string
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		asked = r.URL.Query().Get("after")
		var whole map[string]any
		json.Unmarshal(answer(t, "feed.json"), &whole)
		whole["cursor"] = float64(4706)
		raw, _ := json.Marshal(whole)
		w.Write(raw)
	})
	c := newTestClient(t, srv.URL, key)
	if _, next, err := c.Feed(context.Background(), "4711"); err != nil {
		t.Fatal(err)
	} else if next != "4706" || asked != "4711" {
		t.Fatalf("asked after %q, next cursor %q", asked, next)
	}
}

func TestFeedRefusesACursorThatIsNoWholeNumber(t *testing.T) {
	key := testKey(t)
	var calls int
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls++
		w.Write(answer(t, "feed.json"))
	})
	c := newTestClient(t, srv.URL, key)
	for _, bad := range []string{"abc", "12.5", "1e3", " ", "0x10"} {
		if _, _, err := c.Feed(context.Background(), bad); err == nil {
			t.Errorf("Feed(%q) passed", bad)
		}
	}
	if calls != 0 {
		t.Fatalf("the client sent %d requests for cursors that are none", calls)
	}
}

func TestFeedGoneCarriesTheHead(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusGone)
		w.Write(answer(t, "gone.json"))
	})
	c := newTestClient(t, srv.URL, key)
	events, next, err := c.Feed(context.Background(), "100")
	if !errors.Is(err, acctbroker.ErrFeedGone) {
		t.Fatalf("a gone feed came back as %v", err)
	}
	if next != "4700" || len(events) != 0 {
		t.Fatalf("the feed goes on from %q with %d events, want the head and none", next, len(events))
	}
}

func TestAGoneWithoutAHeadIsAnOrdinaryError(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusGone)
		w.Write([]byte(`{"error":{"code":"cursor_gone","message":"no head here"}}`))
	})
	c := newTestClient(t, srv.URL, key)
	_, next, err := c.Feed(context.Background(), "100")
	if err == nil {
		t.Fatal("a bare 410 passed")
	}
	if errors.Is(err, acctbroker.ErrFeedGone) {
		t.Fatalf("a 410 without a head was told as a gone cursor: %v", err)
	}
	if next != "" {
		t.Fatalf("a 410 without a head carried the cursor %q", next)
	}
}

func TestFeedEndsAtOnceWithItsContext(t *testing.T) {
	key := testKey(t)
	release := make(chan struct{})
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.Write(answer(t, "feed.json"))
	})
	t.Cleanup(func() { close(release) })
	c := newTestClient(t, srv.URL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := c.Feed(ctx, ""); err == nil {
		t.Fatal("a held-open call passed")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the call waited %v after its context ended", d)
	}
}

func TestFeedHasNoTimeoutOfItsOwn(t *testing.T) {
	c := newTestClient(t, "https://account.example", testKey(t))
	if c.http.Timeout != 0 {
		t.Fatalf("the client carries a timeout of its own: %v", c.http.Timeout)
	}
}

func TestReclaimCheckMapsTheServiceAnswer(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path != "/v1/reclaim:check" {
			t.Errorf("the reclaim check went to %s", r.URL.Path)
		}
		var req struct {
			AccountID string `json:"account_id"`
		}
		json.Unmarshal(body, &req)
		if req.AccountID != keyAccountID {
			t.Errorf("the reclaim check asked about %q", req.AccountID)
		}
		w.Write(answer(t, "reclaim.json"))
	})
	c := newTestClient(t, srv.URL, key)
	yes, err := c.ReclaimCheck(context.Background(), keyAccountID)
	if err != nil {
		t.Fatal(err)
	}
	if yes {
		t.Fatal("not_now was told as a yes")
	}
}

func TestReclaimCheckOfEveryAnswer(t *testing.T) {
	cases := map[string]bool{
		`{"reclaim":"yes"}`:     true,
		`{"reclaim":"no"}`:      false,
		`{"reclaim":"not_now"}`: false,
		`{"reclaim":"maybe"}`:   false,
	}
	for answer, wantYes := range cases {
		t.Run(answer, func(t *testing.T) {
			key := testKey(t)
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, reqBody []byte) {
				w.Write([]byte(answer))
			})
			c := newTestClient(t, srv.URL, key)
			yes, err := c.ReclaimCheck(context.Background(), keyAccountID)
			if answer == `{"reclaim":"maybe"}` {
				if err == nil {
					t.Fatal("an answer that is none of the three passed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if yes != wantYes {
				t.Fatalf("the answer %q came back as %v", answer, yes)
			}
		})
	}
}

func TestReclaimCheckOfAnUnknownAccount(t *testing.T) {
	key := testKey(t)
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		respondError(w, 404, "not_found", "no such account")
	})
	c := newTestClient(t, srv.URL, key)
	if _, err := c.ReclaimCheck(context.Background(), keyAccountID); err == nil {
		t.Fatal("an unknown account passed")
	}
}
