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
// machine restart stopped or archived, or that the runtime lost to an error, has
// its session still open and must cost nothing either; every other state may be
// running and is charged.
func TestBillable_OnlyWhatMayRunIsCharged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"items":[
			{"id":"a","state":"started"},{"id":"b","state":"stopped"},{"id":"c","state":"archived"},
			{"id":"d","state":"starting"},{"id":"e","state":"error"},{"id":"f","state":"STOPPED"},
			{"id":"g","state":"build_failed"},{"id":"h","state":"stopping"},{"id":"i","state":"a new one"},
			{"id":"j","state":"archiving"}],"nextCursor":null}`)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)

	got, err := daytonaBillable{daytona.NewClient(srv.URL, "key")}.BillableSandboxIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"a": true, "b": false, "c": false, "d": true, "e": false, "f": false, "g": false, "h": true, "i": true, "j": false}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("billable = %v, want %v", got, want)
	}
}
