package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestCLIStopOn202SaysNotConfirmedAndExitsZero(t *testing.T) {
	f := newCLIFixtureAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop") {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"the runtime is busy"}`))
			return
		}
		w.Write([]byte(`{}`))
	})
	out, err := runCLI(t, f, "stop", "--api", f.brokerURL, "--key", f.keyHex, "--id", f.sandboxID)
	if err != nil {
		t.Fatalf("the command did not exit zero: %v (%s)", err, out)
	}
	if !strings.Contains(out, "The provider has not confirmed the stop yet; running is not charged any more.") {
		t.Fatalf("out = %s", out)
	}
}
