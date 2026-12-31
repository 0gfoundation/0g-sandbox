package auth

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const rpcSecret = "https://rpc.example/secret-key"

type rpcFailingResolver struct{}

func (rpcFailingResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return common.Address{}, nil, time.Time{}, errors.New("dial " + rpcSecret + ": connect: connection refused")
}

func newAppKey(t *testing.T) *ecKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func appTestEngineWithRedis(t *testing.T, rdb *redis.Client, resolver appauth.Resolver, trust func(string) bool) *gin.Engine {
	t.Helper()
	r := gin.New()
	r.POST("/api/x", AppMiddleware(rdb, "provider-app", resolver, resolver, trust, func() time.Time { return fixedAppNow }), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"app_id": c.GetString("app_id")})
	})
	return r
}

func captureStdLog(t *testing.T) *strings.Builder {
	t.Helper()
	buf := &strings.Builder{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

func bodyError(t *testing.T, body []byte) string {
	t.Helper()
	var out map[string]string
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out["error"]
}

func TestAppMiddlewareResolveFailureAnswers503WithoutDetail(t *testing.T) {
	key := newAppKey(t)
	r, _ := appTestEngine(t, rpcFailingResolver{}, trustBroker)
	hdr := mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)
	w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a failing identity lookup must answer 503, got %d %s", w.Code, w.Body.String())
	}
	if got := bodyError(t, w.Body.Bytes()); got != "identity lookup failed" {
		t.Errorf("body must carry the fixed text, got %q", got)
	}
	if strings.Contains(w.Body.String(), rpcSecret) || strings.Contains(w.Body.String(), "rpc.example") {
		t.Errorf("body must not carry the resolver's detail: %s", w.Body.String())
	}
}

func TestAppMiddlewareResolveFailureLogsDetailOncePerMinute(t *testing.T) {
	buf := captureStdLog(t)
	appAuthLogMu.Lock()
	appAuthLogLast = map[string]time.Time{}
	appAuthLogMu.Unlock()
	key := newAppKey(t)
	r, _ := appTestEngine(t, rpcFailingResolver{}, trustBroker)
	for i := 0; i < 10; i++ {
		hdr := mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)
		w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr})
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("request %d must answer 503, got %d %s", i, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), rpcSecret) {
			t.Fatalf("request %d leaked the resolver detail: %s", i, w.Body.String())
		}
	}
	lines := 0
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.Contains(line, rpcSecret) {
			lines++
		}
	}
	if lines != 1 {
		t.Errorf("ten failed lookups must log the detail exactly once, got %d lines in:\n%s", lines, buf.String())
	}
}

func TestAppMiddlewareResolveFailureConcurrentRequestsOneLogLine(t *testing.T) {
	buf := captureStdLog(t)
	appAuthLogMu.Lock()
	appAuthLogLast = map[string]time.Time{}
	appAuthLogMu.Unlock()
	key := newAppKey(t)
	r, _ := appTestEngine(t, rpcFailingResolver{}, trustBroker)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hdr := mustSign(t, key, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)
			w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr})
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("concurrent request must answer 503, got %d %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), rpcSecret) {
				t.Errorf("concurrent request leaked the resolver detail: %s", w.Body.String())
			}
		}()
	}
	wg.Wait()
	lines := strings.Count(buf.String(), rpcSecret)
	if lines != 1 {
		t.Errorf("ten concurrent failed lookups must log the detail exactly once, got %d lines in:\n%s", lines, buf.String())
	}
}

func TestAppMiddlewareNonceStoreDownAnswers503(t *testing.T) {
	key := newAppKey(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close()
	r := appTestEngineWithRedis(t, rdb, fixedResolverFor(t, key), trustBroker)
	nonce, _ := appauth.NewNonce()
	hdr := mustSignNonce(t, key, "provider-app", fixedAppNow, nonce)
	w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a failed nonce store must answer 503, got %d %s", w.Code, w.Body.String())
	}
	if got := bodyError(t, w.Body.Bytes()); got != "nonce store unavailable" {
		t.Errorf("body must carry the fixed text, got %q", got)
	}
}

func TestAppMiddlewareRefusalTextsStaySentinel(t *testing.T) {
	key := newAppKey(t)
	otherKey := newAppKey(t)
	resolver := fixedResolverFor(t, key)

	t.Run("wrong signature", func(t *testing.T) {
		r, _ := appTestEngine(t, resolver, trustBroker)
		hdr := mustSign(t, otherKey, "broker", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)
		w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d want 401", w.Code)
		}
		if got := bodyError(t, w.Body.Bytes()); got != appauth.ErrSignerMismatch.Error() {
			t.Errorf("body error: got %q want %q", got, appauth.ErrSignerMismatch.Error())
		}
	})

	t.Run("used nonce", func(t *testing.T) {
		r, _ := appTestEngine(t, resolver, trustBroker)
		nonce, _ := appauth.NewNonce()
		hdr := mustSignNonce(t, key, "provider-app", fixedAppNow, nonce)
		if w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr}); w.Code != http.StatusOK {
			t.Fatalf("first use refused: %d", w.Code)
		}
		w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d want 401", w.Code)
		}
		if got := bodyError(t, w.Body.Bytes()); got != appauth.ErrNonceSeen.Error() {
			t.Errorf("body error: got %q want %q", got, appauth.ErrNonceSeen.Error())
		}
	})

	t.Run("unknown app", func(t *testing.T) {
		r, _ := appTestEngine(t, resolver, trustBroker)
		hdr := mustSign(t, key, "unknown-app", "provider-app", http.MethodPost, "/api/x", nil, nil, fixedAppNow)
		w := doApp(t, r, appReq{http.MethodPost, "/api/x", nil, hdr})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d want 401", w.Code)
		}
		if got := bodyError(t, w.Body.Bytes()); got != appauth.ErrUntrustedApp.Error() {
			t.Errorf("body error: got %q want %q", got, appauth.ErrUntrustedApp.Error())
		}
	})
}
