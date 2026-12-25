package accounthttp

import (
	"context"
	"crypto/ecdsa"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

func shortRegistrationWaits(t *testing.T) {
	t.Helper()
	oldSoon, oldLate, oldEvery := registerRetrySoon, registerRetryLate, reregisterEvery
	registerRetrySoon, registerRetryLate, reregisterEvery = 5*time.Millisecond, 10*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		registerRetrySoon, registerRetryLate, reregisterEvery = oldSoon, oldLate, oldEvery
	})
}

func registerAnswer(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	return []byte(`{"product":"sandbox","name":"Sandbox","app_id":"sandbox-1","app_signer":"` +
		strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()) +
		`","scopes":["lookup","usage"]}`)
}

func TestKeepRegisteredTriesAgainSoonOnNotAttested(t *testing.T) {
	shortRegistrationWaits(t)
	key := testKey(t)
	var attempts int64
	var alerts int64
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if attempts < 2 {
			attempts++
			respondError(w, 403, "not_attested", "the scan has not seen this node yet")
			return
		}
		w.Write(registerAnswer(t, key))
	})
	c := newTestClient(t, srv.URL, key)
	var product string
	var scopes []string
	c.OnRegistered = func(p string, s []string) { product, scopes = p, s }
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c.KeepRegistered(ctx, func(status int, code, message string) { alerts++ })
	if attempts < 3 {
		t.Fatalf("the client registered %d times", attempts)
	}
	if alerts != 0 {
		t.Fatalf("a first 403 not_attested alerted %d times", alerts)
	}
	if product != "sandbox" || len(scopes) != 2 || scopes[0] != "lookup" || scopes[1] != "usage" {
		t.Fatalf("the registration came through as %q %v", product, scopes)
	}
}

func TestKeepRegisteredAlertsOnRefusedAnswers(t *testing.T) {
	shortRegistrationWaits(t)
	for _, tc := range []struct {
		status int
		code   string
		alerts bool
	}{
		{404, "unknown_app", true},
		{409, "key_conflict", true},
		{503, "unavailable", false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			key := testKey(t)
			var alerts int64
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
				respondError(w, tc.status, tc.code, "no")
			})
			c := newTestClient(t, srv.URL, key)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			c.KeepRegistered(ctx, func(status int, code, message string) {
				alerts++
				if status != tc.status || code != tc.code || message != "no" {
					t.Errorf("the alert carried (%d, %q, %q)", status, code, message)
				}
			})
			if tc.alerts && alerts == 0 {
				t.Fatalf("a %d %s alerted nobody", tc.status, tc.code)
			}
			if !tc.alerts && alerts != 0 {
				t.Fatalf("a %d %s alerted %d times", tc.status, tc.code, alerts)
			}
		})
	}
}

func TestALookupAnswered401RegistersAgain(t *testing.T) {
	shortRegistrationWaits(t)
	key := testKey(t)
	var registrations int64
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/v1/apps:register" {
			registrations++
			w.Write(registerAnswer(t, key))
			return
		}
		respondError(w, 401, "invalid_credential", "register first")
	})
	c := newTestClient(t, srv.URL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go c.KeepRegistered(ctx, func(status int, code, message string) {
		t.Errorf("nobody expected an alert: %d %s %s", status, code, message)
	})
	waitFor(t, time.Second, func() bool { return registrations == 1 })
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.LookupKey(context.Background(), "0x5aab96053f3e94c9b9a09f33669435e7ef1beaed")
		}()
	}
	wg.Wait()
	waitFor(t, time.Second, func() bool { return registrations >= 2 })
	time.Sleep(50 * time.Millisecond)
	if n := registrations; n != 2 {
		t.Fatalf("twenty refused lookups led to %d registrations, want one more", n)
	}
}

func TestKeepRegisteredAlertsOnABadAnswer(t *testing.T) {
	cases := []struct {
		name   string
		answer string
	}{
		{"another signer", `{"product":"sandbox","name":"Sandbox","app_id":"sandbox-1",` +
			`"app_signer":"0x0000000000000000000000000000000000000001","scopes":["lookup","usage"]}`},
		{"no usage scope", `{"product":"sandbox","name":"Sandbox","app_id":"sandbox-1",` +
			`"app_signer":"%s","scopes":["lookup"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shortRegistrationWaits(t)
			key := testKey(t)
			signer := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
			answer := tc.answer
			if strings.Contains(answer, "%s") {
				answer = strings.Replace(answer, "%s", signer, 1)
			}
			var alerts int64
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
				w.Write([]byte(answer))
			})
			c := newTestClient(t, srv.URL, key)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			c.KeepRegistered(ctx, func(status int, code, message string) { alerts++ })
			if alerts == 0 {
				t.Fatal("a bad registration answer alerted nobody")
			}
		})
	}
}

func TestKeepRegisteredEndsWithItsContext(t *testing.T) {
	shortRegistrationWaits(t)
	for _, during := range []string{"a wait", "registration"} {
		t.Run("during "+during, func(t *testing.T) {
			key := testKey(t)
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
				if during == "registration" {
					select {
					case <-r.Context().Done():
					case <-time.After(10 * time.Second):
					}
				}
				respondError(w, 403, "not_attested", "hold")
			})
			c := newTestClient(t, srv.URL, key)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				c.KeepRegistered(ctx, func(status int, code, message string) {})
				close(done)
			}()
			time.Sleep(2 * time.Millisecond)
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the loop kept running after its context ended")
			}
		})
	}
}

func waitFor(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}
