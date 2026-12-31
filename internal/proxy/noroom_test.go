package proxy

import (
	"context"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/billing"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

const fullMachine = `{"statusCode":400,"error":"Bad Request","message":"Total memory limit exceeded. Maximum allowed: 12GiB.\nTo increase concurrency limits, upgrade your organization's Tier by visiting http://localhost:3000/dashboard/limits."}`

func fullRuntime(t *testing.T, sb daytona.Sandbox, status int, answer string) *httptest.Server {
	t.Helper()
	runtime, _ := mockDaytona(t, []daytona.Sandbox{sb})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			io.WriteString(w, answer) //nolint:errcheck
			return
		}
		runtime.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A full machine is no fault of the request: the wallet that pays by deposit
// reads that there is no room, not the runtime's words, and keeps its money.
func TestAFullMachineOnTheDepositWay(t *testing.T) {
	const create, start = "/api/sandbox", "/api/sandbox/sb-w/start"
	for _, tc := range []struct {
		name, path, answer string
		status, want       int
		says               string
	}{
		{"create, memory", create, fullMachine, 400, 503, noRoomForCreate},
		{"create, processors", create, `{"message":"Total CPU limit exceeded. Maximum allowed: 8."}`, 400, 503, noRoomForCreate},
		{"create, disk", create, `{"message":"Total disk limit exceeded. Maximum allowed: 1024GiB."}`, 400, 503, noRoomForCreate},
		{"create, no runner", create, `{"message":"No available runners"}`, 400, 503, noRoomForCreate},
		{"start, memory", start, fullMachine, 400, 503, noRoomForStart},
		{"start, no runner", start, `{"message":"No available runners"}`, 400, 503, noRoomForStart},
		{"start, another refusal", start, `{"message":"Sandbox is not in valid state"}`, 400, 400, "Sandbox is not in valid state"},
		{"start, the words in a 500", start, fullMachine, 500, 500, "Total memory limit exceeded"},
		{"stop, the same words", "/api/sandbox/sb-w/stop", fullMachine, 400, 400, "Total memory limit exceeded"},
		{"one sandbox too large", create, `{"message":"Memory request 8GB exceeds maximum allowed per sandbox (4GB)."}`, 400, 400, "exceeds maximum allowed per sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			sb := daytona.Sandbox{ID: "sb-w", CPU: 2, Memory: 4, State: "stopped", Labels: map[string]string{"daytona-owner": "0xW"}}
			srv := fullRuntime(t, sb, tc.status, tc.answer)
			r := gin.New()
			api := r.Group("/api", func(c *gin.Context) { c.Set("wallet_address", "0xW"); c.Next() })
			NewHandler(daytona.NewClient(srv.URL, "test-key"), &mockBilling{}, &mockBalChecker{bal: big.NewInt(1_000_000)}, nil, nil,
				big.NewInt(100), big.NewInt(1), new(big.Int), new(big.Int), "0xPROV",
				nil, "", rdb, zap.NewNop(), "", nil, nil, 60).Register(api)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"snapshot":"snap-x"}`))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)
			if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.says) {
				t.Fatalf("answered %d %s, want %d with %q", w.Code, w.Body.String(), tc.want, tc.says)
			}
			if tc.want == 503 && strings.Contains(w.Body.String(), "localhost") {
				t.Fatalf("the runtime's own words reach the caller: %s", w.Body.String())
			}
			if got := billing.GetReserved(context.Background(), rdb, "0xW", "0xPROV"); got.Sign() != 0 {
				t.Fatalf("the refused request left %s reserved", got)
			}
		})
	}
}

// The same on the account way, where the broker reads the 503 as "ask the next provider".
func TestAFullMachineOnTheAccountWay(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-a", State: "stopped", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-9", rateLabel: "1000:2000:3000"}}
	f := newAccountRouteFixtureRaw(t, fullRuntime(t, sb, 400, fullMachine), &[][]byte{})
	w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, withRatePayload())
	if w.Code != 503 || !strings.Contains(w.Body.String(), noRoomForStart) {
		t.Fatalf("the start answered %d %s", w.Code, w.Body.String())
	}
	w = f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-full"))
	if w.Code != 503 || !strings.Contains(w.Body.String(), noRoomForCreate) {
		t.Fatalf("the create answered %d %s", w.Code, w.Body.String())
	}
	if f.mr.Exists("acctorder:o-full") {
		t.Fatal("the refused create still holds its order")
	}
}
