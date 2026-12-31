package main_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"

	"encoding/hex"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

type g6Recording struct {
	mu       sync.Mutex
	actions  []string
	paths    []string
	payloads []string
	bodies   []string
	broker   bool
}

func (r *g6Recording) record(rw http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	var msg struct {
		Action  string          `json:"action"`
		Payload json.RawMessage `json:"payload"`
	}
	decoded, _ := base64.StdEncoding.DecodeString(req.Header.Get("X-Signed-Message"))
	json.Unmarshal(decoded, &msg)
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.URL.Path == "/api/info" {
		grantees := ""
		if r.broker {
			grantees = `,"grantee_apps":["attestor"]`
		}
		rw.Write([]byte(`{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"` + grantees + `}`))
		return
	}
	r.paths = append(r.paths, req.Method+" "+req.URL.RequestURI())
	r.actions = append(r.actions, msg.Action)
	r.payloads = append(r.payloads, string(msg.Payload))
	r.bodies = append(r.bodies, string(body))
	if r.broker && req.URL.Path == "/api/grants" && string(msg.Payload) != string(body) {
		rw.WriteHeader(http.StatusBadRequest)
		rw.Write([]byte(`{"error":"bad_request","field":"payload"}`))
		return
	}
	switch {
	case req.URL.Path == "/api/grants" && req.Method == http.MethodPost:
		rw.Write([]byte(`{"owner":"0xa","grantee":"0xb","app_id":"attestor","actions":["create","delete"],"valid_until":1,"created_at":1}`))
	case req.URL.Path == "/api/sandbox" && req.Method == http.MethodPost:
		rw.Write([]byte(`{"id":"sbx-g6","provider_app_id":"prov-1","state":"started"}`))
	case req.URL.Path == "/api/sandbox":
		rw.Write([]byte(`[]`))
	case req.URL.Path == "/v1/account":
		rw.Write([]byte(`{"serve":true,"reason":"","left_micros":100}`))
	default:
		rw.Write([]byte(`{}`))
	}
}

func g6Server(t *testing.T, broker bool) (*httptest.Server, *g6Recording) {
	rec := &g6Recording{broker: broker}
	srv := httptest.NewServer(http.HandlerFunc(rec.record))
	t.Cleanup(srv.Close)
	return srv, rec
}

func g6UserKey(t *testing.T) string {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return hexOf(crypto.FromECDSA(key))
}

func hexOf(b []byte) string { return hex.EncodeToString(b) }

func TestG6GrantCreateTakesCreateAndDeleteAndRepeatsTheBody(t *testing.T) {
	key := g6UserKey(t)
	grantee := "0x" + strings.Repeat("11", 20)
	until := time.Now().Add(24 * time.Hour).Unix()
	for name, brokerCheck := range map[string]bool{"a provider that ignores the payload": false, "a broker that checks the payload": true} {
		srv, rec := g6Server(t, brokerCheck)
		out, err := runUser(t, "grant", "--api", srv.URL, "--key", key,
			"--grantee", grantee, "--actions", "create,delete", "--valid-until", itoa(until))
		if err != nil {
			t.Fatalf("grant create and delete against %s: %v\n%s", name, err, out)
		}
		rec.mu.Lock()
		if len(rec.bodies) != 1 {
			t.Fatalf("%s: the command was not sent: %s", name, out)
		}
		var want map[string]any
		json.Unmarshal([]byte(`{"actions":["create","delete"],"valid_until":`+itoa(until)+`}`), &want)
		var got map[string]any
		json.Unmarshal([]byte(rec.bodies[0]), &got)
		if !reflect.DeepEqual(got["actions"], want["actions"]) || got["valid_until"] != want["valid_until"] {
			t.Fatalf("%s: body %s, want %v", name, rec.bodies[0], want)
		}
		paths := rec.paths
		rec.mu.Unlock()
		if paths[0] != "POST /api/grants" {
			t.Fatalf("%s: path %s", name, paths[0])
		}
	}
}

func itoa(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestG6CreateListAndAccountTakeOnBehalfOf(t *testing.T) {
	key := g6UserKey(t)
	srv, rec := g6Server(t, true)
	onBehalf := "0x" + strings.Repeat("22", 20)
	base := []string{"--api", srv.URL, "--key", key}
	out, err := runUser(t, append(append([]string{"create"}, base...), "--snapshot", "agentdna-base", "--on-behalf-of", onBehalf)...)
	if err != nil {
		t.Fatalf("create --on-behalf-of: %v\n%s", err, out)
	}
	out, err = runUser(t, append(append([]string{"list"}, base...), "--on-behalf-of", onBehalf)...)
	if err != nil {
		t.Fatalf("list --on-behalf-of: %v\n%s", err, out)
	}
	out, err = runUser(t, append(append([]string{"account"}, base...), "--on-behalf-of", onBehalf)...)
	if err != nil {
		t.Fatalf("account --on-behalf-of: %v\n%s", err, out)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	wants := []string{
		"POST /api/sandbox?on_behalf_of=" + onBehalf,
		"GET /api/sandbox?on_behalf_of=" + onBehalf,
		"GET /v1/account?on_behalf_of=" + onBehalf,
	}
	if len(rec.paths) != len(wants) {
		t.Fatalf("paths %v", rec.paths)
	}
	for i := range wants {
		if rec.paths[i] != wants[i] {
			t.Fatalf("path %d = %s, want %s", i, rec.paths[i], wants[i])
		}
		method, path, _ := strings.Cut(wants[i], " ")
		if rec.actions[i] != method+":"+path {
			t.Fatalf("action %d = %q must name the query: %s", i, rec.actions[i], wants[i])
		}
	}
}
