package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const paidBy = "0x2222222222222222222222222222222222222222"

// aServer answers /api/info with info and everything else with answer, and
// remembers what else was asked.
func aServer(t *testing.T, info string, status int, answer string) (url string, asked func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/info" {
			io.WriteString(w, info) //nolint:errcheck
			return
		}
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.WriteHeader(status)
		io.WriteString(w, answer) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}
}

const (
	aProviderSays = `{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"}`
	aBrokerSays   = `{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e","grantee_apps":[]}`
)

func TestCLIOrdersForAnotherKeyOnlyAtABroker(t *testing.T) {
	f := newCLIFixture(t)
	commands := [][]string{{"create", "--snapshot", "snap"}, {"list"}, {"account"}}
	for name, info := range map[string]string{"a provider": aProviderSays, "a server that does not say what it is": `no json`} {
		url, asked := aServer(t, info, http.StatusOK, `{"id":"sbx-1"}`)
		for _, command := range commands {
			args := append(append([]string{}, command...), "--api", url, "--key", f.keyHex, "--on-behalf-of", paidBy)
			if out, err := runCLI(t, f, args...); err == nil || !strings.Contains(out, "is for a broker") {
				t.Errorf("%s at %s: exit %v, says %q", command[0], name, err, out)
			}
		}
		if got := asked(); len(got) != 0 {
			t.Errorf("%s was asked %v", name, got)
		}
	}
	// The real broker has no app that may order: it still is a broker.
	for _, command := range commands {
		args := append(append([]string{}, command...), "--api", f.brokerURL, "--key", f.keyHex, "--on-behalf-of", paidBy)
		if out, _ := runCLI(t, f, args...); strings.Contains(out, "is for a broker") {
			t.Errorf("%s does not take a broker for one: %q", command[0], out)
		}
	}
}

func TestCLITellsAnAppOnlyWhatTheBrokerSaid(t *testing.T) {
	f := newCLIFixture(t)
	for answer, says := range map[string]string{
		`{"serve":false,"reason":"suspended","left_micros":5000000}`: "May run sandboxes: no (suspended)\nLeft: $5.0000\n",
		`{"serve":true,"reason":"","left_micros":0}`:                 "May run sandboxes: yes\nLeft: $0.0000\n",
	} {
		url, _ := aServer(t, aBrokerSays, http.StatusOK, answer)
		out, err := runCLI(t, f, "account", "--api", url, "--key", f.keyHex, "--on-behalf-of", paidBy)
		if err != nil || out != says {
			t.Errorf("%s: %v, says %q", answer, err, out)
		}
	}
}

func TestCLIGrantsABrokerNothingWithoutAnEnd(t *testing.T) {
	f := newCLIFixture(t)
	grantee := "0x" + strings.Repeat("11", 20)
	url, asked := aServer(t, aBrokerSays, http.StatusOK, `{}`)
	out, err := runCLI(t, f, "grant", "--api", url, "--key", f.keyHex, "--grantee", grantee)
	if err == nil || !strings.Contains(out, "--valid-until") || len(asked()) != 0 {
		t.Errorf("a grant without an end at a broker: %v, says %q, asked %v", err, out, asked())
	}
	url, asked = aServer(t, aProviderSays, http.StatusOK, `{}`)
	if out, err := runCLI(t, f, "grant", "--api", url, "--key", f.keyHex, "--grantee", grantee); err != nil || len(asked()) != 1 {
		t.Errorf("a grant without an end at a provider: %v, says %q, asked %v", err, out, asked())
	}
}
