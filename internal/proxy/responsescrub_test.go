package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

// ── scrubSealKeyFromBody ─────────────────────────────────────────────────────

func TestScrubSealKeyFromBody_Object(t *testing.T) {
	in := []byte(`{"id":"sb-1","env":{"SANDBOX_SEAL_KEY":"0xdeadbeef","SANDBOX_SEAL_ATTESTATION":"{\"pubkey\":\"0xabc\"}","PATH":"/usr/bin"},"state":"started"}`)
	out := scrubSealKeyFromBody(in)

	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("scrubbed body is not JSON: %s", out)
	}
	env, _ := m["env"].(map[string]any)
	if env == nil {
		t.Fatal("env map missing after scrub")
	}
	if _, still := env[sealKeyEnv]; still {
		t.Error("SANDBOX_SEAL_KEY survived the scrub")
	}
	if env["SANDBOX_SEAL_ATTESTATION"] == nil {
		t.Error("SANDBOX_SEAL_ATTESTATION must be kept — it is the public half")
	}
	if env["PATH"] != "/usr/bin" {
		t.Errorf("unrelated env vars must be kept, PATH=%v", env["PATH"])
	}
}

// The boot ticket an attestor wrote into a sealed sandbox lets its holder
// present that agent's first provision, so the owner reading the sandbox back
// must not see it either — alone or beside the key.
func TestScrubSealKeyFromBody_BootTicket(t *testing.T) {
	for _, in := range [][]byte{
		[]byte(`{"id":"sb-1","env":{"SEAL_BOOT_TICKET":"` + strings.Repeat("ab", 32) + `","SANDBOX_SEAL_ATTESTATION":"{}","ATTESTOR_URL":"https://a"}}`),
		[]byte(`[{"id":"sb-1","env":{"SANDBOX_SEAL_KEY":"0x1","SEAL_BOOT_TICKET":"t"}}]`),
	} {
		out := scrubSealKeyFromBody(in)
		if bytes.Contains(out, []byte(bootTicketEnv)) || bytes.Contains(out, []byte(sealKeyEnv)) {
			t.Errorf("secret env survived: %s", out)
		}
		if bytes.Contains(in, []byte("ATTESTOR_URL")) && !bytes.Contains(out, []byte(`"ATTESTOR_URL":"https://a"`)) {
			t.Errorf("unrelated env must be kept: %s", out)
		}
	}
}

func TestScrubSealKeyFromBody_Array(t *testing.T) {
	in := []byte(`[{"id":"a","env":{"SANDBOX_SEAL_KEY":"0x1"}},{"id":"b","env":{"SANDBOX_SEAL_KEY":"0x2"}},{"id":"c","env":{}}]`)
	out := scrubSealKeyFromBody(in)

	var arr []map[string]any
	if err := json.Unmarshal(out, &arr); err != nil {
		t.Fatalf("scrubbed body is not JSON: %s", out)
	}
	if len(arr) != 3 {
		t.Fatalf("array length changed: %d", len(arr))
	}
	for i, e := range arr {
		env, _ := e["env"].(map[string]any)
		if env == nil {
			t.Fatalf("element %d lost its env map", i)
		}
		if _, still := env[sealKeyEnv]; still {
			t.Errorf("element %d: SANDBOX_SEAL_KEY survived", i)
		}
	}
}

func TestScrubSealKeyFromBody_NoKeyIsByteIdentical(t *testing.T) {
	in := []byte(`{"id":"sb-1","env":{"PATH":"/usr/bin"},"cpu":2,"memory":4}`)
	out := scrubSealKeyFromBody(in)
	if !bytes.Equal(in, out) {
		t.Errorf("body without the key must pass through unchanged\nin:  %s\nout: %s", in, out)
	}
}

func TestScrubSealKeyFromBody_NotJSONPassesThrough(t *testing.T) {
	in := []byte(`SANDBOX_SEAL_KEY mentioned in a plain-text error body`)
	out := scrubSealKeyFromBody(in)
	if !bytes.Equal(in, out) {
		t.Error("non-JSON body must pass through unchanged (cannot parse, cannot scrub)")
	}
}

// Regression: numbers must survive the scrub byte-exact. Wei-scale integers
// exceed float64's exact range (2^53); a naive Unmarshal into any would
// silently corrupt them on re-marshal.
func TestScrubSealKeyFromBody_NumbersRoundTripExactly(t *testing.T) {
	big := "123456789012345678901234567890" // 30 digits, far beyond 2^53
	in := []byte(`{"env":{"SANDBOX_SEAL_KEY":"0x1","amount":` + big + `},"f":1.5,"n":null}`)
	out := scrubSealKeyFromBody(in)

	// Assert on the raw bytes: re-parsing through a plain Unmarshal (no
	// UseNumber) would itself lose precision.
	if !bytes.Contains(out, []byte(`"amount":`+big)) {
		t.Errorf("amount corrupted by scrub:\nwant …%q…\ngot  %s", `"amount":`+big, out)
	}
	if !bytes.Contains(out, []byte(`"f":1.5`)) || !bytes.Contains(out, []byte(`"n":null`)) {
		t.Errorf("other values corrupted: %s", out)
	}
	if bytes.Contains(out, []byte(sealKeyEnv)) {
		t.Errorf("key survived: %s", out)
	}
}

// Deeper "env" keys (not a sandbox object's own env) must be left alone — a
// user service echoing its own JSON through the toolbox owns its bytes. The
// top-level env here carries only innocuous vars, so nothing is a sandbox
// object from the scrubber's perspective and the body must be byte-identical.
func TestScrubSealKeyFromBody_NestedEnvUntouched(t *testing.T) {
	in := []byte(`{"tool":"echo","env":{"PATH":"/x"},"outer":{"env":{"SANDBOX_SEAL_KEY":"0x2"}},"list":[{"env":{"SANDBOX_SEAL_KEY":"0x3"}}]}`)
	out := scrubSealKeyFromBody(in)
	if !bytes.Equal(in, out) {
		t.Errorf("nested env keys must not be touched\nin:  %s\nout: %s", in, out)
	}
}

// ── End-to-end through the reverse proxy ─────────────────────────────────────

// mockDaytonaRawSealed returns a Daytona stand-in that answers EVERY request
// with the raw sealed-sandbox JSON — including env.SANDBOX_SEAL_KEY, exactly
// as Daytona stores it (and as the proxy's typed daytona.Sandbox cannot see).
func mockDaytonaRawSealed(t *testing.T) *httptest.Server {
	t.Helper()
	sealed := `{"id":"sb-sealed","name":"sb-sealed","state":"started",` +
		`"labels":{"daytona-owner":"0xWALLET","0g-sealed":"true"},` +
		`"env":{"SANDBOX_SEAL_KEY":"0x8675309deadbeef","SANDBOX_SEAL_ATTESTATION":"{\"seal_id\":\"abc\"}","PATH":"/usr/bin"},` +
		`"cpu":2,"memory":4}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sealed))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Regression (found live, 2026-09-03): GET /api/sandbox/:id forwarded Daytona's
// sandbox object verbatim, so the owner of a sealed sandbox read its private
// signing key out of env.SANDBOX_SEAL_KEY with one authenticated GET.
func TestForwardedGetSandbox_ScrubsSealKey(t *testing.T) {
	srv := mockDaytonaRawSealed(t)
	dtona := daytona.NewClient(srv.URL, "test-key")
	r := newTestEngine(dtona, &mockBilling{}, "0xWALLET")

	req := httptest.NewRequest(http.MethodGet, "/api/sandbox/sb-sealed", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if bytes.Contains(w.Body.Bytes(), []byte(sealKeyEnv)) {
		t.Errorf("SANDBOX_SEAL_KEY leaked through GET /api/sandbox/:id:\n%s", body)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("SANDBOX_SEAL_ATTESTATION")) {
		t.Error("SANDBOX_SEAL_ATTESTATION (public) must still be present")
	}
	if !bytes.Contains(w.Body.Bytes(), []byte(`"PATH":"/usr/bin"`)) {
		t.Error("unrelated env vars must survive the scrub")
	}
}

// Same leak on the second path: PUT /api/sandbox/:id/labels echoes the updated
// sandbox object.
func TestForwardedLabelsUpdate_ScrubsSealKey(t *testing.T) {
	srv := mockDaytonaRawSealed(t)
	dtona := daytona.NewClient(srv.URL, "test-key")
	r := newTestEngine(dtona, &mockBilling{}, "0xWALLET")

	req := httptest.NewRequest(http.MethodPut, "/api/sandbox/sb-sealed/labels", bytes.NewReader([]byte(`{"labels":{"probe":"x"}}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if bytes.Contains(w.Body.Bytes(), []byte(sealKeyEnv)) {
		t.Errorf("SANDBOX_SEAL_KEY leaked through PUT /api/sandbox/:id/labels:\n%s", w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("SANDBOX_SEAL_ATTESTATION")) {
		t.Error("SANDBOX_SEAL_ATTESTATION (public) must still be present")
	}
}

// Bypass regression: a caller sending its own Accept-Encoding must not end up
// with upstream-COMPRESSED bytes — the scrub scans the body and cannot match
// inside gzip. The Director drops the caller's header; the transport then
// either gets identity or negotiates gzip ITSELF, which it transparently
// decompresses before ModifyResponse runs — so the scrub always sees
// plaintext. Upstream here compresses whenever asked, exactly like a
// compression-enabled Daytona.
func TestForwardedGetSandbox_GzipCannotBypassScrub(t *testing.T) {
	sealed := []byte(`{"id":"sb-sealed","labels":{"daytona-owner":"0xWALLET"},"env":{"SANDBOX_SEAL_KEY":"0xleak","SANDBOX_SEAL_ATTESTATION":"pub"}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write(sealed)
			gz.Close()
			return
		}
		_, _ = w.Write(sealed)
	}))
	t.Cleanup(srv.Close)
	dtona := daytona.NewClient(srv.URL, "test-key")
	r := newTestEngine(dtona, &mockBilling{}, "0xWALLET")

	req := httptest.NewRequest(http.MethodGet, "/api/sandbox/sb-sealed", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	// Whatever encoding came back, the decoded bytes must be scrubbed.
	raw := w.Body.Bytes()
	if strings.Contains(w.Header().Get("Content-Encoding"), "gzip") {
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("gunzip: %v", err)
		}
		raw, _ = io.ReadAll(gr)
	}
	if bytes.Contains(raw, []byte("SANDBOX_SEAL_KEY")) {
		t.Errorf("seal key leaked (encoding=%q): %s", w.Header().Get("Content-Encoding"), raw)
	}
	if !bytes.Contains(raw, []byte("SANDBOX_SEAL_ATTESTATION")) {
		t.Error("attestation (public) must survive")
	}
}

// What a program in a sandbox answers belongs to its user: it is passed on
// unchanged, and while it is still being written.
func TestToolboxAnswer_PassedOnAsItArrives(t *testing.T) {
	const first, rest = `{"env":{"SANDBOX_SEAL_KEY":"the user's own",`, `"n":1}}`
	more := make(chan struct{})
	release := sync.OnceFunc(func() { close(more) })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sandbox/sb-1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"sb-1","state":"started","labels":{"daytona-owner":"0xWALLET"}}`)
	})
	mux.HandleFunc("/api/toolbox/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		<-more
		_, _ = io.WriteString(w, rest)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	front := httptest.NewServer(newTestEngine(daytona.NewClient(srv.URL, "test-key"), &mockBilling{}, "0xWALLET"))
	t.Cleanup(front.Close)
	t.Cleanup(release)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, front.URL+"/api/toolbox/sb-1/toolbox/files/download?path=a.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("nothing arrives before the whole answer is there: %v", err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != first {
		t.Fatalf("the first part: %q, %v", got, err)
	}
	release()
	if end, err := io.ReadAll(resp.Body); err != nil || string(end) != rest {
		t.Fatalf("the rest: %q, %v", end, err)
	}
}
