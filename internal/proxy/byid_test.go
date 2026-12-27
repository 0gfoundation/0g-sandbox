package proxy

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

// A sandbox is addressed by its id. A name in its place is answered like a
// sandbox that does not exist.
func TestSandboxRoutes_TakeTheIDOnly(t *testing.T) {
	const id, name = "6f1c2b1e-0000-4000-8000-000000000001", "my-box"
	var reached []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/sandbox/")
		if r.Method == http.MethodGet && (rest == id || rest == name) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(daytona.Sandbox{ID: id, CPU: 1, Memory: 1, State: "stopped", Labels: map[string]string{ownerLabel: "0xW"}}) //nolint:errcheck
			return
		}
		reached = append(reached, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	hooks := &mockBilling{}
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) { c.Set("wallet_address", "0xW"); c.Next() })
	NewHandler(daytona.NewClient(srv.URL, "key"), hooks, &mockBalChecker{bal: big.NewInt(1e9)}, nil, nil,
		big.NewInt(1), big.NewInt(1), new(big.Int), new(big.Int), "0xPROV", nil, "", rdb, zap.NewNop(), "", nil, nil, 60).Register(api)

	do := func(method, path string) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code
	}
	for _, c := range []struct{ method, path string }{
		{"POST", "/start"}, {"POST", "/stop"}, {"POST", "/archive"}, {"DELETE", ""}, {"GET", ""}, {"POST", "/ssh-access"},
	} {
		if code := do(c.method, "/api/sandbox/"+name+c.path); code < 400 {
			t.Errorf("%s %s by name: %d", c.method, c.path, code)
		}
	}
	if code := do("GET", "/api/toolbox/"+name+"/toolbox/files"); code < 400 {
		t.Errorf("toolbox by name: %d", code)
	}
	if len(reached) != 0 {
		t.Errorf("reached the runtime by name: %v", reached)
	}
	if code := do("POST", "/api/sandbox/"+id+"/start"); code != http.StatusOK {
		t.Fatalf("start by id: %d", code)
	}
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		hooks.mu.Lock()
		n := len(hooks.starts)
		hooks.mu.Unlock()
		if n > 0 {
			break
		}
	}
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	if len(hooks.starts) != 1 || hooks.starts[0] != id {
		t.Errorf("started: %v, want the id once", hooks.starts)
	}
}
