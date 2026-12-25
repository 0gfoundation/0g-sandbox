package auth

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const AppNonceKeyPrefix = "auth:appnonce:"

const maxAppBodyBytes = 1 << 20

const maxAppToolboxBodyBytes = 8 << 20

func maxAppBodyBytesFor(path string) int64 {
	if strings.HasPrefix(path, "/api/toolbox/") {
		return maxAppToolboxBodyBytes
	}
	return maxAppBodyBytes
}

type appNonceStore struct {
	rdb    *redis.Client
	failed bool
}

func (s *appNonceStore) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	fresh, err := s.rdb.SetNX(ctx, AppNonceKeyPrefix+nonce, 1, time.Until(until)).Result()
	if err != nil {
		s.failed = true
	}
	return fresh, err
}

var appAuthSentinels = []error{
	appauth.ErrMissingHeaders,
	appauth.ErrBadEncoding,
	appauth.ErrBadJSON,
	appauth.ErrWrongType,
	appauth.ErrWrongAudience,
	appauth.ErrWrongAction,
	appauth.ErrBodyMismatch,
	appauth.ErrBadNonce,
	appauth.ErrExpired,
	appauth.ErrTooFarFuture,
	appauth.ErrUntrustedApp,
	appauth.ErrBadSignature,
	appauth.ErrSignerMismatch,
	appauth.ErrNonceSeen,
}

func appAuthFailure(err error, nonceStoreFailed bool) (status int, text string) {
	if errors.Is(err, appauth.ErrMixedAuth) {
		return http.StatusBadRequest, appauth.ErrMixedAuth.Error()
	}
	if errors.Is(err, appauth.ErrResolve) {
		return http.StatusServiceUnavailable, "identity lookup failed"
	}
	if nonceStoreFailed && errors.Is(err, appauth.ErrNonceSeen) {
		return http.StatusServiceUnavailable, "nonce store unavailable"
	}
	for _, sentinel := range appAuthSentinels {
		if errors.Is(err, sentinel) {
			return http.StatusUnauthorized, sentinel.Error()
		}
	}
	return http.StatusUnauthorized, "appauth: request refused"
}

var (
	appAuthLogMu        sync.Mutex
	appAuthLogLast      = map[string]time.Time{}
	appAuthLogRateLimit = time.Minute
)

func appAuthLogDetail(kind, detail string) {
	appAuthLogMu.Lock()
	now := time.Now()
	if last, ok := appAuthLogLast[kind]; ok && now.Sub(last) < appAuthLogRateLimit {
		appAuthLogMu.Unlock()
		return
	}
	appAuthLogLast[kind] = now
	appAuthLogMu.Unlock()
	log.Printf("appauth: verify failed: %s: %s", kind, detail)
}

func WantsCurrentIdentity(method, fullPath, action string) bool {
	pattern := fullPath
	if i := strings.Index(pattern, "/sandbox"); i > 0 {
		pattern = pattern[i:]
	}
	switch pattern {
	case "/sandbox":
		return method != http.MethodGet
	case "/sandbox/:id":
		return method != http.MethodGet && method != http.MethodDelete
	case "/sandbox/:id/*action":
		switch action {
		case "/stop", "/archive", "/ssh-access":
			return method != http.MethodPost
		}
		return true
	case "/toolbox/:id/*action", "/api/toolbox/:id/*action":
		return false
	}
	return true
}

func AppMiddleware(rdb *redis.Client, ownAppID string, resolver appauth.Resolver, trust func(appID string) bool, now func() time.Time) gin.HandlerFunc {
	return AppMiddlewareWithKnown(rdb, ownAppID, resolver, nil, trust, now)
}

func AppMiddlewareWithKnown(rdb *redis.Client, ownAppID string, current, known appauth.Resolver, trust func(appID string) bool, now func() time.Time) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader(appauth.AppIDHeader) == "" {
			c.Next()
			return
		}
		if trust != nil && !trust(c.GetHeader(appauth.AppIDHeader)) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": appauth.ErrUntrustedApp.Error()})
			return
		}
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxAppBodyBytesFor(c.Request.URL.Path))
		}
		nonces := &appNonceStore{rdb: rdb}
		resolver := current
		if known != nil && current != nil && !WantsCurrentIdentity(c.Request.Method, c.FullPath(), c.Param("action")) {
			resolver = known
		}
		appID, payload, err := appauth.Verify(c.Request, ownAppID, trust, resolver, nonces, now())
		if err != nil {
			status, text := appAuthFailure(err, nonces.failed)
			appAuthLogDetail(text, err.Error())
			c.AbortWithStatusJSON(status, gin.H{"error": text})
			return
		}
		c.Set("app_id", appID)
		c.Set("app_payload", payload)
		c.Next()
	}
}

func AppOrWalletMiddleware(wallet gin.HandlerFunc, rdb *redis.Client, ownAppID string, resolver appauth.Resolver, trust func(appID string) bool, now func() time.Time) gin.HandlerFunc {
	return AppOrWalletMiddlewareWithKnown(wallet, rdb, ownAppID, resolver, nil, trust, now)
}

func AppOrWalletMiddlewareWithKnown(wallet gin.HandlerFunc, rdb *redis.Client, ownAppID string, current, known appauth.Resolver, trust func(appID string) bool, now func() time.Time) gin.HandlerFunc {
	app := AppMiddlewareWithKnown(rdb, ownAppID, current, known, trust, now)
	return func(c *gin.Context) {
		if c.GetHeader(appauth.AppIDHeader) != "" {
			app(c)
			return
		}
		wallet(c)
	}
}
