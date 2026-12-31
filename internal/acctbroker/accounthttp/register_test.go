package accounthttp

import (
	"context"
	"crypto/ecdsa"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

func shortRegistrationWaits(t *testing.T) {
	t.Helper()
	oldSoon, oldLate, oldEvery := RegisterRetrySoon, RegisterRetryLate, ReregisterEvery
	RegisterRetrySoon, RegisterRetryLate, ReregisterEvery = 5*time.Millisecond, 10*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		RegisterRetrySoon, RegisterRetryLate, ReregisterEvery = oldSoon, oldLate, oldEvery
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
		attempts++
		if attempts <= 2 {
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
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var asked atomic.Int64
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
				if asked.Add(1) > 3 {
					cancel()
				}
				respondError(w, tc.status, tc.code, "no")
			})
			c := newTestClient(t, srv.URL, key)
			var alerts int64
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
	ReregisterEvery = 500 * time.Millisecond
	key := testKey(t)
	var registrations atomic.Int64
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/v1/apps:register" {
			registrations.Add(1)
			w.Write(registerAnswer(t, key))
			return
		}
		respondError(w, 401, "invalid_credential", "register first")
	})
	c := newTestClient(t, srv.URL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	registered := make(chan struct{}, 8)
	c.OnRegistered = func(string, []string) { registered <- struct{}{} }
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		c.KeepRegistered(ctx, func(status int, code, message string) {
			t.Errorf("nobody expected an alert: %d %s %s", status, code, message)
		})
	}()
	defer func() { cancel(); <-ended }()
	<-registered
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.LookupKey(context.Background(), "0x5aab96053f3e94c9b9a09f33669435e7ef1beaed")
		}()
	}
	wg.Wait()
	<-registered
	time.Sleep(50 * time.Millisecond)
	if n := registrations.Load(); n != 2 {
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
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c.KeepRegistered(ctx, func(status int, code, message string) { alerts++; cancel() })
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

func TestARegistrationNobodyAnswersIsTriedAgain(t *testing.T) {
	shortRegistrationWaits(t)
	old := registerLimit
	registerLimit = 50 * time.Millisecond
	t.Cleanup(func() { registerLimit = old })
	key := testKey(t)
	var asked atomic.Int64
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if asked.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		w.Write(registerAnswer(t, key))
	})
	c := newTestClient(t, srv.URL, key)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.OnRegistered = func(string, []string) { cancel() }
	c.KeepRegistered(ctx, func(status int, code, message string) {
		t.Errorf("a call without an answer alerted: %d %s %s", status, code, message)
	})
	if ctx.Err() != context.Canceled {
		t.Fatalf("the broker is not registered after %d tries", asked.Load())
	}
}

func TestAnotherServerAtTheAddressAlerts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"a page", 200, "<html>welcome</html>"},
		{"a redirect", 302, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortRegistrationWaits(t)
			key := testKey(t)
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
				w.Header().Set("Location", "https://elsewhere.example/")
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			})
			c := newTestClient(t, srv.URL, key)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			told := 0
			c.KeepRegistered(ctx, func(status int, code, message string) {
				told = status
				cancel()
			})
			if told != tc.status {
				t.Fatalf("the alert names the status %d, want %d", told, tc.status)
			}
		})
	}
}

func TestCallsThatKeepBeingRefusedRegisterOnceInAWhile(t *testing.T) {
	shortRegistrationWaits(t)
	ReregisterEvery = 200 * time.Millisecond
	key := testKey(t)
	var registrations atomic.Int64
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/v1/apps:register" {
			registrations.Add(1)
			w.Write(registerAnswer(t, key))
			return
		}
		respondError(w, 401, "invalid_credential", "register first")
	})
	c := newTestClient(t, srv.URL, key)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		c.KeepRegistered(ctx, nil)
	}()
	start, calls := time.Now(), 0
	for time.Since(start) < time.Second {
		c.LookupKey(ctx, mixedCaseWallet)
		calls++
	}
	most := 2 + int64(time.Since(start)/ReregisterEvery)
	cancel()
	<-ended
	if n := registrations.Load(); n < 2 || n > most {
		t.Fatalf("%d refused calls led to %d registrations, want 2 to %d", calls, n, most)
	}
}
