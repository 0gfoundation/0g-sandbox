package auth

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const AppNonceKeyPrefix = "auth:appnonce:"

const maxAppBodyBytes = 1 << 20

type appNonceStore struct{ rdb *redis.Client }

func (s appNonceStore) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	return s.rdb.SetNX(ctx, AppNonceKeyPrefix+nonce, 1, time.Until(until)).Result()
}

func AppMiddleware(rdb *redis.Client, ownAppID string, resolver appauth.Resolver, trust func(appID string) bool, now func() time.Time) gin.HandlerFunc {
	nonces := appNonceStore{rdb}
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
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxAppBodyBytes)
		}
		appID, payload, err := appauth.Verify(c.Request, ownAppID, trust, resolver, nonces, now())
		if err != nil {
			status := http.StatusUnauthorized
			if errors.Is(err, appauth.ErrMixedAuth) {
				status = http.StatusBadRequest
			}
			c.AbortWithStatusJSON(status, gin.H{"error": err.Error()})
			return
		}
		c.Set("app_id", appID)
		c.Set("app_payload", payload)
		c.Next()
	}
}

func AppOrWalletMiddleware(wallet gin.HandlerFunc, rdb *redis.Client, ownAppID string, resolver appauth.Resolver, trust func(appID string) bool, now func() time.Time) gin.HandlerFunc {
	app := AppMiddleware(rdb, ownAppID, resolver, trust, now)
	return func(c *gin.Context) {
		if c.GetHeader(appauth.AppIDHeader) != "" {
			app(c)
			return
		}
		wallet(c)
	}
}
