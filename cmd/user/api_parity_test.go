package main

import (
	"net/http"
	"testing"
	"time"
)

func TestUserClientStillUsesTheSystemProxy(t *testing.T) {
	_, pin := selfSignedKey(t)
	for name, spec := range map[string]string{"no pin": "", "pinned": pin} {
		transport := userHTTPClient(spec, otherWait).Transport.(*http.Transport)
		if transport.Proxy == nil {
			t.Fatalf("%s: HTTPS_PROXY is ignored", name)
		}
		if transport.TLSHandshakeTimeout == 0 {
			t.Fatalf("%s: a handshake that never ends has no limit of its own", name)
		}
	}
}

func TestExecWaitsAsLongAsItsCommand(t *testing.T) {
	if got := execWait(600); got <= 600*time.Second {
		t.Fatalf("a command with --timeout 600 is cut off after %v", got)
	}
	if got := execWait(30); got != otherWait {
		t.Fatalf("a short command waits %v, want %v", got, otherWait)
	}
}
