package main

import (
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const (
	toolboxPrefix    = "/api/toolbox/"
	maxBodyBytes     = 1 << 20
	maxToolboxBody   = 32 << 20
	headerReadLimit  = 10 * time.Second
	bodyReadLimit    = 60 * time.Second
	toolboxReadLimit = 10 * time.Minute
	idleLimit        = 2 * time.Minute
)

// limitedServer bounds how long a request may take to arrive. Go lifts the read
// deadline as soon as the body is read, so an answer may take any time.
func limitedServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: headerReadLimit,
		ReadTimeout:       bodyReadLimit,
		IdleTimeout:       idleLimit,
	}
}

// boundBodies keeps what a request may send small everywhere but on the toolbox,
// whose uploads also get more time than the server's ReadTimeout.
func boundBodies() gin.HandlerFunc {
	return func(c *gin.Context) {
		limit := int64(maxBodyBytes)
		if strings.HasPrefix(c.Request.URL.Path, toolboxPrefix) {
			limit = maxToolboxBody
			_ = http.NewResponseController(c.Writer).SetReadDeadline(time.Now().Add(toolboxReadLimit))
		}
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		}
		c.Next()
	}
}

// recoverPanics answers a panic with 500. An answer that broke off on the way is
// not ended here: the connection has to be cut, or a file that is not whole
// looks whole to the caller.
func recoverPanics(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			p := recover()
			if p == nil {
				return
			}
			if p == http.ErrAbortHandler {
				panic(p)
			}
			log.Error("panic while serving a request", zap.String("method", c.Request.Method), zap.String("route", c.FullPath()),
				zap.Any("panic", p), zap.ByteString("stack", debug.Stack()))
			if c.Writer.Written() {
				panic(http.ErrAbortHandler)
			}
			c.AbortWithStatus(http.StatusInternalServerError)
		}()
		c.Next()
	}
}
