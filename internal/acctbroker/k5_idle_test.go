package acctbroker

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAnIdleConnectionIsDroppedAfterTheLimit(t *testing.T) {
	setLimit(t, &gatewayIdleConnTimeout, 30*time.Millisecond)
	fresh := &countingListener{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{}`))
	}))
	fresh.Listener = srv.Listener
	srv.Listener = fresh
	srv.Start()
	defer srv.Close()

	g := NewGateway(mustECDSA(t), "broker-1", false)
	l := &Listing{AppID: "prov-1", URL: srv.URL}
	for i := 0; i < 3; i++ {
		if _, _, err := g.Forward(t.Context(), l, http.MethodGet, "/api/info", nil, nil); err != nil {
			t.Fatalf("forward %d: %v", i, err)
		}
	}
	if got := fresh.count(); got != 1 {
		t.Fatalf("%d dials for three calls in a row, want 1", got)
	}
	time.Sleep(80 * time.Millisecond)
	if _, _, err := g.Forward(t.Context(), l, http.MethodGet, "/api/info", nil, nil); err != nil {
		t.Fatalf("forward after the idle limit: %v", err)
	}
	if got := fresh.count(); got != 2 {
		t.Fatalf("%d dials after the idle limit, want a new dial", got)
	}
}

func TestPinnedTransportAlsoDropsIdleConnections(t *testing.T) {
	setLimit(t, &gatewayIdleConnTimeout, 30*time.Millisecond)
	tr, err := pinnedTransport([]string{"1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	if tr.IdleConnTimeout != 30*time.Millisecond {
		t.Fatalf("pinnedTransport idle timeout = %v, want the configured limit", tr.IdleConnTimeout)
	}
}
