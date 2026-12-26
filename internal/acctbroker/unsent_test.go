package acctbroker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

func TestEveryFailureBeforeARequestLeavesTheBrokerIsUnsent(t *testing.T) {
	good := func(context.Context, string, string, string) ([]string, error) { return []string{"ab"}, nil }
	for _, tc := range []struct {
		name, url, method string
		pins              func(context.Context, string, string, string) ([]string, error)
	}{
		{"a url that is not https", "http://p.example", "POST", good},
		{"no pin source", "https://p.example", "POST", nil},
		{"the identity lookup failed", "https://p.example", "POST", func(context.Context, string, string, string) ([]string, error) {
			return nil, errors.New("scan is down")
		}},
		{"the identity lookup timed out", "https://p.example", "POST", func(context.Context, string, string, string) ([]string, error) { return nil, errLookupTimedOut }},
		{"no pins", "https://p.example", "POST", func(context.Context, string, string, string) ([]string, error) { return nil, nil }},
		{"a pin that is not a hash", "https://p.example", "POST", good},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGateway(mustECDSA(t), "broker-1", true)
			g.pinSource = tc.pins
			_, _, err := g.Forward(context.Background(), &Listing{AppID: "prov-1",
				URL: tc.url}, tc.method, "/api/sandbox", []byte("{}"), []byte("{}"))
			if !errors.Is(err, ErrRequestUnsent) || errors.Is(err, ErrRequestUnanswered) {
				t.Fatalf("nothing left the broker, the error must say so: %v", err)
			}
		})
	}
}

type stuckConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *stuckConn) Write([]byte) (int, error) { <-c.closed; return 0, net.ErrClosed }

func (c *stuckConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func TestARequestCutOffWhileItIsWrittenIsNotCalledUnsent(t *testing.T) {
	setLimit(t, &otherCallLimit, 30*time.Millisecond)
	g := NewGateway(mustECDSA(t), "broker-1", false)
	ours, theirs := net.Pipe()
	defer theirs.Close()
	stuck := &stuckConn{Conn: ours, closed: make(chan struct{})}
	g.client.Transport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return stuck, nil }}
	_, _, err := g.Forward(context.Background(), &Listing{AppID: "prov-1",
		URL: "http://p.example"}, "GET", "/api/info", make([]byte, 64<<10), []byte("{}"))
	if !errors.Is(err, ErrRequestUnanswered) {
		t.Fatalf("part of the request may be with the provider, the error must not call it unsent: %v", err)
	}
}

func TestACreateMovesOnWhenOneProviderCannotBeLookedUp(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	ctx := context.Background()
	second, err := f.store.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	f.br.ProviderGateway = forwardFunc(func(_ context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		if method != http.MethodPost || path != "/api/sandbox" {
			return http.StatusOK, []byte(`{}`), nil
		}
		asked = append(asked, l.AppID)
		if len(asked) == 1 {
			return 0, nil, errors.Join(ErrRequestUnsent, errLookupTimedOut)
		}
		return http.StatusOK, []byte(`{"id":"sbx-new","cpu":2,"memory":4,"disk":10,"state":"started"}`), nil
	})
	rec := f.create(t, func(b map[string]any) { delete(b, "provider_app_id") })
	if rec.Code != http.StatusOK || len(asked) != 2 || asked[0] == asked[1] {
		t.Fatalf("the create must go to the next provider, got %d %s after asking %v (first listing %s)", rec.Code, rec.Body.String(), asked, second.AppID)
	}
	var placing int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM orders WHERE state=?`, OrderPlacing).Scan(&placing); err != nil {
		t.Fatal(err)
	}
	if placing != 0 {
		t.Fatalf("an order whose create never left must be abandoned at once, %d are still open to a second try", placing)
	}
}

type forwardFunc func(context.Context, *Listing, string, string, []byte, []byte) (int, []byte, error)

func (f forwardFunc) Forward(ctx context.Context, l *Listing, method, path string, body, payload []byte) (int, []byte, error) {
	return f(ctx, l, method, path, body, payload)
}

func (f *userFixture) create(t *testing.T, change func(map[string]any)) *httptest.ResponseRecorder {
	t.Helper()
	body := createBody(f, change)
	req := httptest.NewRequest(http.MethodPost, "/api/sandbox", bytes.NewReader(body))
	for k, v := range f.signUserReq(t, http.MethodPost, "/api/sandbox", body, f.key) {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec
}

func TestARepeatedCreateIsTriedAgainAfterEveryAnswerThatDoesNotRefuseIt(t *testing.T) {
	for _, status := range []int{302, 425, 501, 502, 504, 507, 520, 599} {
		t.Run(http.StatusText(status), func(t *testing.T) { b12Row(t, status, `{}`, nil, b12TriedAgain) })
	}
	for _, status := range []int{402, 405, 410, 451} {
		t.Run(http.StatusText(status), func(t *testing.T) { b12Row(t, status, `{}`, nil, b12Abandoned) })
	}
}

type countingResolver struct {
	mu    sync.Mutex
	calls int
	gate  chan struct{}
}

func (r *countingResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	<-r.gate
	return common.Address{}, nil, time.Now().Add(time.Hour), nil
}

func TestCallersThatArriveTogetherStartOneLookup(t *testing.T) {
	for round := 0; round < 200; round++ {
		r := &countingResolver{gate: make(chan struct{})}
		b := &Broker{Resolver: r,
			Now: time.Now}
		start := make(chan struct{})
		var ready, done sync.WaitGroup
		for i := 0; i < 16; i++ {
			ready.Add(1)
			done.Add(1)
			go func() {
				defer done.Done()
				ready.Done()
				<-start
				b.resolveApp(context.Background(), "prov-1") //nolint:errcheck
			}()
		}
		ready.Wait()
		close(start)
		time.Sleep(200 * time.Microsecond)
		close(r.gate)
		done.Wait()
		r.mu.Lock()
		calls := r.calls
		r.mu.Unlock()
		if calls != 1 {
			t.Fatalf("round %d: sixteen callers at once started %d lookups, want 1", round, calls)
		}
	}
}
