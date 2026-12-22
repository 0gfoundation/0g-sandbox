package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const b8AnswerEnv = `{"SANDBOX_SEAL_ATTESTATION":"b8-cert-value","API_KEY":"b8-api-key-value","SEAL_BOOT_TICKET":"b8-boot-ticket-value","SANDBOX_SEAL_KEY":"b8-seal-key-value"}`

var b8ForbiddenValues = []string{"b8-api-key-value", "b8-boot-ticket-value", "b8-seal-key-value"}

func b8Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	return code, parsed, string(resp)
}

func b8AssertValuesAbsent(t *testing.T, f *userFixture, logs *observer.ObservedLogs, where string, responseBody string) {
	t.Helper()
	for _, v := range b8ForbiddenValues {
		if strings.Contains(responseBody, v) {
			t.Fatalf("a forbidden env value reached the user's answer %s: %s", v, responseBody)
		}
		for _, p := range []string{f.dbPath, f.dbPath + "-wal"} {
			raw, err := readFileBytes(p)
			if err != nil {
				t.Fatal(err)
			}
			if raw != nil && strings.Contains(string(raw), v) {
				t.Fatalf("a forbidden env value reached the database files (%s) %s", where, v)
			}
		}
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, v) || logFieldsContain(entry, v) {
				t.Fatalf("a forbidden env value reached the log (%s): %s", where, entry.Message)
			}
		}
	}
}

func logFieldsContain(entry observer.LoggedEntry, needle string) bool {
	for _, f := range entry.Context {
		if s, ok := f.Interface.(string); ok && strings.Contains(s, needle) {
			return true
		}
		if f.String != "" && strings.Contains(f.String, needle) {
			return true
		}
	}
	return false
}

func TestB8SealedCreateAnswersOnlyTheContainerKeyCertificate(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(b8AnswerEnv)
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("sealed create: code %d body %s", code, resp)
	}
	env, ok := parsed["env"].(map[string]any)
	if !ok || len(env) != 1 || env["SANDBOX_SEAL_ATTESTATION"] != "b8-cert-value" {
		t.Fatalf("the sealed create answer must carry only the container key certificate: %s", resp)
	}
	b8AssertValuesAbsent(t, f, logs, "sealed create", resp)
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	gCode, gResp := f.call(t, http.MethodGet, "/api/sandbox/"+sbx, nil, nil)
	if gCode != http.StatusOK {
		t.Fatalf("get: code %d body %s", gCode, gResp)
	}
	var gParsed map[string]any
	json.Unmarshal(gResp, &gParsed)
	if _, has := gParsed["env"]; has {
		t.Fatalf("a get answer must not carry env: %s", gResp)
	}
	lCode, lResp := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if lCode != http.StatusOK {
		t.Fatalf("list: code %d body %s", lCode, lResp)
	}
	if strings.Contains(string(lResp), "b8-cert-value") || strings.Contains(string(lResp), `"env"`) {
		t.Fatalf("the list answer must not carry env: %s", lResp)
	}
}

func TestB8UnsealedCreateAnswersNoEnv(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(b8AnswerEnv)
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("unsealed create: code %d body %s", code, resp)
	}
	if _, has := parsed["env"]; has {
		t.Fatalf("an unsealed create must not answer env: %s", resp)
	}
	b8AssertValuesAbsent(t, f, logs, "unsealed create", resp)
}

func TestB8CertificateThatIsNotAStringIsDropped(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(`{"SANDBOX_SEAL_ATTESTATION":42,"API_KEY":"b8-api-key-value"}`)
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("sealed create with a non-string certificate: code %d body %s", code, resp)
	}
	if _, has := parsed["env"]; has {
		t.Fatalf("a certificate that is not a string must be dropped: %s", resp)
	}
	b8AssertValuesAbsent(t, f, logs, "non-string certificate", resp)
}

func TestB8SealedCreateWithoutACertificateWarnsOnce(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("sealed create without a certificate must still succeed: code %d body %s", code, resp)
	}
	if _, has := parsed["env"]; has {
		t.Fatalf("no certificate, no env: %s", resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	warns := []observer.LoggedEntry{}
	for _, e := range logs.All() {
		if e.Level == zap.WarnLevel {
			warns = append(warns, e)
		}
	}
	matching := 0
	for _, e := range warns {
		if strings.Contains(e.Message, "certificate") && logFieldEquals(e, "provider", "prov-1") && logFieldEquals(e, "order", orders[0].ID) {
			matching++
		}
	}
	if matching != 1 {
		t.Fatalf("want one warning naming the provider and the order, got %d in %+v", matching, warns)
	}
}

func logFieldEquals(entry observer.LoggedEntry, key, want string) bool {
	for _, f := range entry.Context {
		if f.Key == key && f.Interface == want {
			return true
		}
		if f.Key == key && f.String == want {
			return true
		}
	}
	return false
}
