package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type flakySetHook struct {
	remains *int32
}

func (h *flakySetHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *flakySetHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "set" && strings.Contains(cmd.String(), `"state":"created"`) {
			if atomic.AddInt32(h.remains, -1) >= 0 {
				return redis.ErrClosed
			}
		}
		return next(ctx, cmd)
	}
}

func (h *flakySetHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestAccountRoute_FinalOrderKeySetRetries(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-new", "o-retry")})
	remains := int32(1)
	f.rdb.AddHook(&flakySetHook{remains: &remains})
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-retry")); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		v, err := f.rdb.Get(context.Background(), "acctorder:o-retry").Result()
		if err == nil && strings.Contains(v, `"state":"created"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the created order key must survive a transient failure of its Set call, got %q %v", v, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-retry")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-new") {
		t.Fatalf("a create whose ledger was written must not spawn a second sandbox, got %d %s", w.Code, w.Body.String())
	}
	creates := 0
	for _, b := range *f.captured {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if _, ok := m["labels"].(map[string]any); ok {
				creates++
			}
		}
	}
	if creates != 1 {
		t.Fatalf("one order must own one sandbox even when its order-key Set fails once, saw %d Daytona creates", creates)
	}

	f.mr.FastForward(time.Hour)
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-retry")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-new") {
		t.Fatalf("a repeat create an hour after the retried write must still return the first sandbox, got %d %s", w.Code, w.Body.String())
	}
	creates = 0
	for _, b := range *f.captured {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if _, ok := m["labels"].(map[string]any); ok {
				creates++
			}
		}
	}
	if creates != 1 {
		t.Fatalf("no in-flight window may survive the retried write, saw %d Daytona creates", creates)
	}
}
