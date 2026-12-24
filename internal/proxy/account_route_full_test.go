package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestAFullProviderSaysItHasNoRoom(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    int
		want503 bool
	}{
		{name: "no available runners", status: http.StatusBadRequest, body: `{"error":"Bad Request","message":"No available runners"}`, want: http.StatusServiceUnavailable, want503: true},
		{name: "no available runners in a region", status: http.StatusBadRequest, body: `{"error":"Bad Request","message":"No available runners in region us"}`, want: http.StatusServiceUnavailable, want503: true},
		{name: "the words in the error field", status: http.StatusBadRequest, body: `{"error":"No available runners"}`, want: http.StatusServiceUnavailable, want503: true},
		{name: "the words as a list", status: http.StatusBadRequest, body: `{"message":["No available runners in region us"]}`, want: http.StatusServiceUnavailable, want503: true},
		{name: "the same words in a 500", status: http.StatusInternalServerError, body: `{"message":"No available runners"}`, want: http.StatusInternalServerError},
		{name: "another 400", status: http.StatusBadRequest, body: `{"error":"Bad Request","message":"unknown snapshot \"snap-x\""}`, want: http.StatusBadRequest},
		{name: "a snapshot of that name", status: http.StatusBadRequest, body: `{"error":"Bad Request","message":"Snapshot No available runners is removing"}`, want: http.StatusBadRequest},
		{name: "a 400 with no words", status: http.StatusBadRequest, body: `{}`, want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := &[][]byte{}
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				buf := make([]byte, 4096)
				n, _ := r.Body.Read(buf)
				mu.Lock()
				*captured = append(*captured, buf[:n])
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)
			f := newAccountRouteFixtureRaw(t, srv, captured)
			w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-full"))
			if w.Code != tc.want {
				t.Fatalf("answered %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if tc.want503 {
				if w.Body.String() != `{"error":"this provider has no room for another sandbox right now"}` {
					t.Fatalf("the answer says %s", w.Body.String())
				}
			} else if strings.Contains(w.Body.String(), "no room") {
				t.Fatalf("another refusal reads as a full machine: %s", w.Body.String())
			}
			if f.mr.Exists("acctorder:o-full") {
				t.Fatal("the refused create still holds its order")
			}
			same, _ := f.rdb.SetNX(context.Background(), "acctorder:o-full", "x", 0).Result()
			if !same {
				t.Fatal("the order key is not free")
			}
		})
	}
}
