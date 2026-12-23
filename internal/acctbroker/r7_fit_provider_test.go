package acctbroker

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const r7DaytonaSandbox = `{"id":"sbx-1","name":"agent-7","state":"started","labels":{"daytona-owner":"acct:acc-1","0g-sealed":"true"},"cpu":2,"memory":4,"disk":10,"snapshot":"agentdna-base"}`

func TestR7SandboxBodyWithDaytonaShapesIsParsed(t *testing.T) {
	out, _, ok := parsedJSONBody(200, []byte(r7DaytonaSandbox))
	if !ok {
		t.Fatalf("a Daytona sandbox object was refused")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != "sbx-1" || got["snapshot"] != "agentdna-base" || got["name"] != "agent-7" || got["state"] != "started" {
		t.Fatalf("fields lost: %s", out)
	}
	labels, _ := got["labels"].(map[string]any)
	if labels["0g-sealed"] != "true" {
		t.Fatalf("labels lost: %s", out)
	}
}

func TestR7SandboxBodyDropsAWronglyTypedFieldOnly(t *testing.T) {
	body := `{"id":"sbx-1","state":"started","cpu":2,"memory":4,"disk":10,"snapshot":{"id":"s"},"labels":"oops","unknown_field":"leak"}`
	out, _, ok := parsedJSONBody(200, []byte(body))
	if !ok {
		t.Fatalf("one wrongly typed field refused the whole body")
	}
	var got map[string]any
	json.Unmarshal(out, &got)
	if got["id"] != "sbx-1" || got["state"] != "started" {
		t.Fatalf("well-typed fields lost: %s", out)
	}
	for _, f := range []string{"snapshot", "labels", "unknown_field"} {
		if _, has := got[f]; has {
			t.Fatalf("%s should have been dropped: %s", f, out)
		}
	}
}

func TestR7CreateAnswers200WithTheSandboxOfARealProvider(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create against a Daytona-shaped answer: code %d body %v", code, parsed)
	}
	if parsed["snapshot"] != "agentdna-base" || parsed["id"] == "" || parsed["provider_app_id"] == "" {
		t.Fatalf("create answer = %v", parsed)
	}
}

func TestR7CreateForwardsTheFieldsAProviderAcceptsByteForByte(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw := `{"snapshot":"agentdna-base","provider_app_id":"prov-1","name":"agent-7","env":{"B":"2","A":"1 é"},"labels":{"team":"x"},"sealed":false,"seal_id":"0123456789abcdef0123456789abcdef","publicPorts":[8080,3000],"user":"agent","target":"us","networkBlockAll":false,"networkAllowList":"10.0.0.0/8"}`
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", []byte(raw), nil)
	if code != http.StatusOK {
		t.Fatalf("create with provider fields: code %d body %s", code, resp)
	}
	forwarded, _ := f.prov1.lastCreateBody.Load().(string)
	for _, want := range []string{
		`"env":{"B":"2","A":"1 é"}`, `"labels":{"team":"x"}`, `"publicPorts":[8080,3000]`, `"name":"agent-7"`,
		`"seal_id":"0123456789abcdef0123456789abcdef"`, `"snapshot":"agentdna-base"`, `"user":"agent"`, `"target":"us"`,
		`"networkBlockAll":false`, `"networkAllowList":"10.0.0.0/8"`, `"sealed":false`,
	} {
		if !strings.Contains(forwarded, want) {
			t.Fatalf("forwarded body lacks %s byte for byte: %s", want, forwarded)
		}
	}
	if strings.Contains(forwarded, "provider_app_id") {
		t.Fatalf("forwarded body carries a broker field: %s", forwarded)
	}
}

func TestR7CreateRefusesFieldsNoProviderAccepts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, field := range []string{"image", "registry", "public", "volumes", "autoStopInterval", "autoArchiveInterval", "autoDeleteInterval", "gpu", "class", "buildinfo", "linkedSandbox"} {
		before := f.prov1.creates.Load() + f.prov2.creates.Load()
		code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", field: "x"})
		if code != http.StatusBadRequest {
			t.Fatalf("%s: code %d, want 400", field, code)
		}
		if f.prov1.creates.Load()+f.prov2.creates.Load() != before {
			t.Fatalf("%s reached a provider", field)
		}
	}
}

func TestR7PlacingForwardRowIsGoneOnceTheOrderOpens(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw := `{"snapshot":"agentdna-base","env":{"SECRET":"r7-env-marker-value"}}`
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", []byte(raw), nil)
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %s", code, resp)
	}
	rows, err := f.store.ListPlacingForwards(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if strings.Contains(string(r.ForwardBody), "r7-env-marker-value") {
			t.Fatalf("the env value is still stored after the order opened")
		}
	}
}
