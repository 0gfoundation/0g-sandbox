package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type parityBilling struct {
	mu      sync.Mutex
	started []string
}

func (m *parityBilling) OnCreate(context.Context, string, string, int, int) {}
func (m *parityBilling) OnStart(_ context.Context, id, _ string, _, _ int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.started = append(m.started, id)
}
func (m *parityBilling) startedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.started)
}
func (m *parityBilling) OnStop(context.Context, string)                {}
func (m *parityBilling) OnDelete(context.Context, string)              {}
func (m *parityBilling) OnArchive(context.Context, string)             {}
func (m *parityBilling) EnsureSession(context.Context, string, string) {}

func TestWalletRouteParity_StartOnOwnedSandbox(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-mine", State: "stopped", CPU: 1, Memory: 2, Labels: map[string]string{ownerLabel: "0xOWNER"}}
	srv, _ := mockDaytona(t, []daytona.Sandbox{sb})
	dtona := daytona.NewClient(srv.URL, "key")
	bh := &parityBilling{}
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	h := NewHandler(dtona, bh, nil, nil, nil, nil, nil, nil, nil, "", nil, "", rdb, zap.NewNop(), "", nil, nil, 0)
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) {
		c.Set("wallet_address", "0xOWNER")
		c.Next()
	})
	h.Register(api)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/sandbox/sb-mine/start", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("wallet start on own sandbox: %d %s", w.Code, w.Body.String())
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if bh.startedCount() == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("wallet start must fire the billing start hook exactly once, saw %d", len(bh.started))
}
