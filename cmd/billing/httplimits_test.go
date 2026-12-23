package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func limitedRouter(t *testing.T, handler gin.HandlerFunc) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(recoverPanics(zap.NewNop()), boundBodies())
	r.Any("/api/*rest", handler)
	return r
}

func serveLimited(t *testing.T, handler http.Handler, change func(*http.Server)) string {
	t.Helper()
	srv := limitedServer("", handler)
	if change != nil {
		change(srv)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

func TestABodyIsSmallEverywhereButOnTheToolbox(t *testing.T) {
	r := limitedRouter(t, func(c *gin.Context) {
		_, err := io.ReadAll(c.Request.Body)
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.Status(http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			t.Error(err)
		}
		c.Status(http.StatusOK)
	})
	for _, c := range []struct {
		path string
		size int
		want int
	}{
		{"/api/sandbox", maxBodyBytes, 200},
		{"/api/sandbox", maxBodyBytes + 1, 413},
		{"/api/sandbox/x/start", maxBodyBytes + 1, 413},
		{"/api/toolboxes/x", maxBodyBytes + 1, 413},
		{"/api/toolbox/x/toolbox/files/upload", maxBodyBytes + 1, 200},
		{"/api/toolbox/x/toolbox/files/upload", maxToolboxBody + 1, 413},
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, c.path, bytes.NewReader(make([]byte, c.size))))
		if rec.Code != c.want {
			t.Errorf("%s with %d bytes: %d, want %d", c.path, c.size, rec.Code, c.want)
		}
	}
}

// slowPost sends its body in two halves with a wait between them.
func slowPost(t *testing.T, addr, path string, wait time.Duration) (int, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nfirst") //nolint:errcheck
	time.Sleep(wait)
	io.WriteString(conn, "secnd") //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func TestABodyHasToArriveInTimeAndAnUploadGetsMore(t *testing.T) {
	r := limitedRouter(t, func(c *gin.Context) {
		body, err := io.ReadAll(c.Request.Body)
		if err != nil || string(body) != "firstsecnd" {
			c.Status(http.StatusBadRequest)
			return
		}
		c.Status(http.StatusOK)
	})
	addr := serveLimited(t, r, func(s *http.Server) { s.ReadTimeout = 300 * time.Millisecond })
	if code, _ := slowPost(t, addr, "/api/sandbox", 700*time.Millisecond); code == http.StatusOK {
		t.Error("a body that came too late was read")
	}
	if code, err := slowPost(t, addr, "/api/toolbox/x/toolbox/files/upload", 700*time.Millisecond); code != http.StatusOK {
		t.Errorf("an upload that takes longer than another body may: %d, %v", code, err)
	}
}

func TestAnAnswerMayTakeLongerThanTheRequestMay(t *testing.T) {
	r := limitedRouter(t, func(c *gin.Context) {
		io.ReadAll(c.Request.Body) //nolint:errcheck
		for range 6 {
			io.WriteString(c.Writer, "x") //nolint:errcheck
			c.Writer.Flush()
			select {
			case <-c.Request.Context().Done():
				t.Errorf("%s: the request was given up while it was served: %v", c.Request.Method, context.Cause(c.Request.Context()))
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
	addr := serveLimited(t, r, func(s *http.Server) {
		s.ReadHeaderTimeout, s.ReadTimeout, s.IdleTimeout = 200*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond
	})
	for _, body := range []string{"", "ten bytes."} {
		for _, path := range []string{"/api/sandbox", "/api/toolbox/x/toolbox/process/execute"} {
			resp, err := http.Post("http://"+addr+path, "text/plain", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(got) != "xxxxxx" {
				t.Errorf("%s with %d bytes: %q, %v", path, len(body), got, err)
			}
		}
	}
}

func TestNobodyHoldsAConnectionWithHalfAHeader(t *testing.T) {
	r := limitedRouter(t, func(c *gin.Context) { c.Status(http.StatusOK) })
	addr := serveLimited(t, r, func(s *http.Server) {
		if s.ReadHeaderTimeout <= 0 || s.ReadHeaderTimeout > time.Minute || s.IdleTimeout <= 0 || s.ReadTimeout <= 0 {
			t.Errorf("limits: header %v, request %v, idle %v", s.ReadHeaderTimeout, s.ReadTimeout, s.IdleTimeout)
		}
		s.ReadHeaderTimeout = 200 * time.Millisecond
	})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "GET /api/x HTTP/1.1\r\nHost: x\r\n") //nolint:errcheck
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadAll(conn); err != nil {
		t.Fatalf("the connection is still open: %v", err)
	}
}

func TestAnAnswerThatBrokeOffDoesNotLookWhole(t *testing.T) {
	for name, broken := range map[string]any{"the relay gives up": http.ErrAbortHandler, "a defect": "boom"} {
		r := limitedRouter(t, func(c *gin.Context) {
			io.WriteString(c.Writer, strings.Repeat("a", 1000)) //nolint:errcheck
			c.Writer.Flush()
			panic(broken)
		})
		addr := serveLimited(t, r, func(s *http.Server) { s.ErrorLog = nil })
		resp, err := http.Get("http://" + addr + "/api/toolbox/x/toolbox/files/download")
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil {
			t.Errorf("%s: the caller got a whole answer of %d bytes", name, len(got))
		}
	}
}

func TestAPanicBeforeTheAnswerIsA500(t *testing.T) {
	r := limitedRouter(t, func(c *gin.Context) { panic("boom") })
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/x", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
}
