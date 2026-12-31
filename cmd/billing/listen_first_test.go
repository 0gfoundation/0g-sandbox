package main

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTheServerAnswersAsSoonAsListenThenServeReturns(t *testing.T) {
	for _, withTLS := range []bool{false, true} {
		for range 20 {
			probe, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := probe.Addr().String()
			probe.Close()
			srv := &http.Server{Addr: addr, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "here") })}
			scheme := "http://"
			if withTLS {
				lent := httptest.NewTLSServer(http.NotFoundHandler())
				srv.TLSConfig = &tls.Config{Certificates: lent.TLS.Certificates}
				lent.Close()
				scheme = "https://"
			}
			if err := listenThenServe(srv, withTLS, func(err error) { t.Errorf("serving failed: %v", err) }); err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}}
			resp, err := client.Get(scheme + addr)
			if err != nil {
				t.Fatalf("tls=%v: the first request finds nobody: %v", withTLS, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) != "here" {
				t.Fatalf("tls=%v: answer %q", withTLS, body)
			}
			srv.Close()
		}
	}
}

func TestAPortInUseIsAnErrorOfTheStart(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := listenThenServe(&http.Server{Addr: held.Addr().String()}, false, func(error) {}); err == nil {
		t.Fatal("a port in use is no error")
	}
}
