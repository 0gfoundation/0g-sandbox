package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/billing"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type smallMachine struct {
	*httptest.Server
	mu       sync.Mutex
	places   int
	full     string
	boxes    map[string]*daytona.Sandbox
	listedAs map[string]string
	freeAt   map[string]time.Time
	asked    []string
	refused  int
	looks    int
	then     func()
}

func newSmallMachine(t *testing.T, places int, boxes ...daytona.Sandbox) *smallMachine {
	t.Helper()
	m := &smallMachine{places: places, full: fullMachine, boxes: map[string]*daytona.Sandbox{}, listedAs: map[string]string{}, freeAt: map[string]time.Time{}}
	for _, sb := range boxes {
		m.boxes[sb.ID] = &sb
	}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.Close)
	return m
}

func (m *smallMachine) used(but string) int {
	n := 0
	for id, sb := range m.boxes {
		counts := sb.State == "started" || sb.State == "stopping" || sb.State == "destroying" || time.Now().Before(m.freeAt[id])
		if id != but && counts {
			n++
		}
	}
	return n
}

func (m *smallMachine) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	id, _ := strings.CutPrefix(r.URL.Path, "/api/sandbox/")
	id, isStart := strings.CutSuffix(id, "/start")
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/snapshots/"):
		io.WriteString(w, `{"id":"snap","name":"snap","cpu":1,"mem":1,"state":"active"}`) //nolint:errcheck
	case r.Method == http.MethodGet && r.URL.Path == "/api/sandbox":
		listed := []daytona.Sandbox{}
		for id, sb := range m.boxes {
			one := *sb
			if state, isLate := m.listedAs[id]; isLate {
				one.State = state
			}
			listed = append(listed, one)
		}
		json.NewEncoder(w).Encode(map[string]any{"items": listed}) //nolint:errcheck
	case r.Method == http.MethodGet && m.boxes[id] == nil:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet:
		m.looks++
		json.NewEncoder(w).Encode(m.boxes[id]) //nolint:errcheck
	default:
		body, _ := io.ReadAll(r.Body)
		m.asked = append(m.asked, string(body))
		if m.used(id) >= m.places {
			m.refused++
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, m.full) //nolint:errcheck
			if m.then != nil {
				m.then()
				m.then = nil
			}
			return
		}
		if !isStart {
			var asked daytona.Sandbox
			json.Unmarshal(body, &asked) //nolint:errcheck
			id = fmt.Sprintf("sb-new-%d", len(m.boxes))
			m.boxes[id] = &daytona.Sandbox{ID: id, Labels: asked.Labels}
		}
		m.boxes[id].State = "started"
		json.NewEncoder(w).Encode(m.boxes[id]) //nolint:errcheck
	}
}

func (m *smallMachine) becomes(id, state string, counted time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if state == "" {
		delete(m.boxes, id)
		return
	}
	m.boxes[id].State = state
	m.freeAt[id] = time.Now().Add(counted)
}

func (m *smallMachine) counts() (asked []string, refused, running int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.asked...), m.refused, m.used("")
}

func waitsBriefly(t *testing.T, leaves, counted time.Duration) {
	t.Helper()
	l, c, e := leavesWithin, countedAfter, lookEvery
	leavesWithin, countedAfter, lookEvery = leaves, counted, 5*time.Millisecond
	t.Cleanup(func() { leavesWithin, countedAfter, lookEvery = l, c, e })
}

func depositWay(t *testing.T, m *smallMachine, wallet string) (func(ctx context.Context, path string) *httptest.ResponseRecorder, *redis.Client) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) { c.Set("wallet_address", wallet); c.Next() })
	NewHandler(daytona.NewClient(m.URL, "test-key"), &mockBilling{}, &mockBalChecker{bal: big.NewInt(1_000_000)}, nil, nil,
		big.NewInt(100), big.NewInt(1), new(big.Int), new(big.Int), "0xPROV",
		nil, "", rdb, zap.NewNop(), "", nil, nil, 60).Register(api)
	return func(ctx context.Context, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"snapshot":"snap-x","name":"n"}`)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}, rdb
}

func box(id, owner, state string) daytona.Sandbox {
	return daytona.Sandbox{ID: id, CPU: 1, Memory: 1, State: state, Labels: map[string]string{ownerLabel: owner}}
}

func TestACreateTakesThePlaceOfTheOwnersStoppingSandbox(t *testing.T) {
	waitsBriefly(t, 5*time.Second, time.Second)
	for name, leave := range map[string]func(m *smallMachine){
		"it stops":                         func(m *smallMachine) { m.becomes("sb-old", "stopped", 0) },
		"its place is counted a bit later": func(m *smallMachine) { m.becomes("sb-old", "stopped", 80*time.Millisecond) },
		"it ends in an error":              func(m *smallMachine) { m.becomes("sb-old", "error", 0) },
		"it is deleted":                    func(m *smallMachine) { m.becomes("sb-old", "", 0) },
	} {
		t.Run(name, func(t *testing.T) {
			m := newSmallMachine(t, 2, box("sb-old", "0xW", "stopping"), box("sb-else", "0xElse", "started"))
			m.listedAs["sb-old"] = "started"
			create, _ := depositWay(t, m, "0xw")
			time.AfterFunc(60*time.Millisecond, func() { leave(m) })
			w := create(context.Background(), "/api/sandbox")
			if w.Code != 200 || !strings.Contains(w.Body.String(), "sb-new-") {
				t.Fatalf("answered %d %s", w.Code, w.Body.String())
			}
			asked, refused, running := m.counts()
			if refused < 1 || running != 2 {
				t.Fatalf("refused %d times, %d running", refused, running)
			}
			for _, body := range asked {
				if body != asked[0] || !strings.Contains(body, `"snap-x"`) && !strings.Contains(body, `"snap"`) {
					t.Fatalf("the create changed on its way: %q, then %q", asked[0], body)
				}
			}
		})
	}
}

func TestAPlaceThatIsFreeBeforeAnybodyLooks(t *testing.T) {
	waitsBriefly(t, 5*time.Second, time.Second)
	for _, tc := range []struct{ name, listed, becomes string }{
		{"it has stopped", "", "stopped"},
		{"it has stopped and the list does not know", "stopping", "stopped"},
		{"it is gone", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newSmallMachine(t, 1, box("sb-old", "0xW", "stopping"))
			if tc.listed != "" {
				m.listedAs["sb-old"] = tc.listed
			}
			m.then = func() {
				if tc.becomes == "" {
					delete(m.boxes, "sb-old")
					return
				}
				m.boxes["sb-old"].State = tc.becomes
			}
			create, _ := depositWay(t, m, "0xW")
			if w := create(context.Background(), "/api/sandbox"); w.Code != 200 {
				t.Fatalf("answered %d %s", w.Code, w.Body.String())
			}
			if asked, refused, running := m.counts(); len(asked) != 2 || refused != 1 || running != 1 {
				t.Fatalf("asked %d times, refused %d times, %d running", len(asked), refused, running)
			}
		})
	}
}

func TestAStartTakesThePlaceOfTheOwnersStoppingSandbox(t *testing.T) {
	waitsBriefly(t, 5*time.Second, time.Second)
	m := newSmallMachine(t, 1, box("sb-one", "0xW", "stopping"), box("sb-two", "0xW", "stopped"))
	start, _ := depositWay(t, m, "0xW")
	time.AfterFunc(60*time.Millisecond, func() { m.becomes("sb-one", "stopped", 0) })
	if w := start(context.Background(), "/api/sandbox/sb-two/start"); w.Code != 200 {
		t.Fatalf("answered %d %s", w.Code, w.Body.String())
	}
	if _, refused, running := m.counts(); refused < 1 || running != 1 {
		t.Fatalf("refused %d times, %d running", refused, running)
	}
}

func TestTheAccountWayTakesThePlaceOfItsStoppingSandbox(t *testing.T) {
	waitsBriefly(t, 5*time.Second, time.Second)
	m := newSmallMachine(t, 1, box("sb-old", "acct:acc-1", "stopping"))
	f := newAccountRouteFixtureRaw(t, m.Server, &[][]byte{})
	time.AfterFunc(60*time.Millisecond, func() { m.becomes("sb-old", "stopped", 0) })
	w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-next"))
	if w.Code != 200 {
		t.Fatalf("answered %d %s", w.Code, w.Body.String())
	}
	if _, refused, running := m.counts(); refused < 1 || running != 1 {
		t.Fatalf("refused %d times, %d running", refused, running)
	}
	again := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-next"))
	if _, _, running := m.counts(); again.Code != 200 || running != 1 {
		t.Fatalf("the same order again answered %d, %d running", again.Code, running)
	}
}

func TestNobodyWaitsForAPlaceThatIsNotComing(t *testing.T) {
	waitsBriefly(t, 5*time.Second, time.Second)
	for _, tc := range []struct {
		name string
		old  daytona.Sandbox
		says string
		want int
		asks int
	}{
		{"the owner's other sandbox runs", box("sb-old", "0xW", "started"), fullMachine, 503, 2},
		{"somebody else's sandbox is stopping", box("sb-old", "0xElse", "stopping"), fullMachine, 503, 2},
		{"the account of the same name is not the wallet", box("sb-old", "acct:0xW", "stopping"), fullMachine, 503, 2},
		{"a stop frees no disk", box("sb-old", "0xW", "stopping"), `{"message":"Total disk limit exceeded. Maximum allowed: 1024GiB."}`, 503, 1},
		{"it was refused for another reason", box("sb-old", "0xW", "stopping"), `{"message":"Memory request 8GB exceeds maximum allowed per sandbox (4GB)."}`, 400, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newSmallMachine(t, 1, tc.old)
			m.full = tc.says
			create, rdb := depositWay(t, m, "0xW")
			began := time.Now()
			w := create(context.Background(), "/api/sandbox")
			if w.Code != tc.want || time.Since(began) > time.Second {
				t.Fatalf("answered %d %s after %s", w.Code, w.Body.String(), time.Since(began))
			}
			if asked, _, _ := m.counts(); len(asked) != tc.asks {
				t.Fatalf("asked %d times", len(asked))
			}
			if got := billing.GetReserved(context.Background(), rdb, "0xW", "0xPROV"); got.Sign() != 0 {
				t.Fatalf("the refused create left %s reserved", got)
			}
		})
	}
}

func TestAWaitForAPlaceEnds(t *testing.T) {
	t.Run("the sandbox does not stop in time", func(t *testing.T) {
		waitsBriefly(t, 100*time.Millisecond, time.Second)
		m := newSmallMachine(t, 1, box("sb-old", "0xW", "stopping"))
		create, _ := depositWay(t, m, "0xW")
		w := create(context.Background(), "/api/sandbox")
		if w.Code != 503 || !strings.Contains(w.Body.String(), noRoomForCreate) {
			t.Fatalf("answered %d %s", w.Code, w.Body.String())
		}
		if asked, _, _ := m.counts(); len(asked) != 2 {
			t.Fatalf("asked %d times", len(asked))
		}
	})
	t.Run("somebody else was quicker", func(t *testing.T) {
		waitsBriefly(t, 5*time.Second, 50*time.Millisecond)
		m := newSmallMachine(t, 1, box("sb-old", "0xW", "stopping"), box("sb-else", "0xElse", "stopped"))
		create, _ := depositWay(t, m, "0xW")
		time.AfterFunc(40*time.Millisecond, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.boxes["sb-old"].State, m.boxes["sb-else"].State = "stopped", "started"
		})
		w := create(context.Background(), "/api/sandbox")
		if w.Code != 503 || !strings.Contains(w.Body.String(), noRoomForCreate) {
			t.Fatalf("answered %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("whoever asked for the start has gone", func(t *testing.T) {
		waitsBriefly(t, time.Minute, time.Second)
		m := newSmallMachine(t, 1, box("sb-one", "0xW", "stopping"), box("sb-two", "0xW", "stopped"))
		start, _ := depositWay(t, m, "0xW")
		ctx, leave := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer leave()
		began := time.Now()
		start(ctx, "/api/sandbox/sb-two/start")
		if time.Since(began) > 5*time.Second {
			t.Fatalf("it went on for %s", time.Since(began))
		}
		if _, _, running := m.counts(); running != 1 {
			t.Fatalf("%d running", running)
		}
	})
}
