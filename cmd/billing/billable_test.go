package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

// A stop closes the session, so a stopped sandbox costs nothing. One that a
// machine restart stopped or archived has its session still open and must cost
// nothing either; every other state may be running and is charged.
func TestBillable_OnlyWhatMayRunIsCharged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"items":[
			{"id":"a","state":"started"},{"id":"b","state":"stopped"},{"id":"c","state":"archived"},
			{"id":"d","state":"starting"},{"id":"e","state":"error"},{"id":"f","state":"STOPPED"}],"nextCursor":null}`)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)

	got, err := daytonaBillable{daytona.NewClient(srv.URL, "key")}.BillableSandboxIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"a": true, "d": true, "e": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("billable = %v, want %v", got, want)
	}
}
