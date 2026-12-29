package main_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func brokerTLSCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "broker"},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(parsed.RawSubjectPublicKeyInfo)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(sum[:])
}

var userCLIDir string

var buildUserCLI = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "user-cli")
	if err != nil {
		return "", err
	}
	userCLIDir = dir
	bin := filepath.Join(dir, "user")
	if out, err := exec.Command("go", "build", "-o", bin, "../user").CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the command line: %w\n%s", err, out)
	}
	return bin, nil
})

func TestMain(m *testing.M) {
	code := m.Run()
	if userCLIDir != "" {
		os.RemoveAll(userCLIDir)
	}
	os.Exit(code)
}

func runUser(t *testing.T, args ...string) (string, error) {
	t.Helper()
	bin, err := buildUserCLI()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, args...).CombinedOutput()
	return string(out), err
}

func TestTheUserCommandLineReachesABrokerThroughItsPinnedTLSKey(t *testing.T) {
	cert, pin := brokerTLSCert(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			w.Write([]byte(`{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"}`))
		case "/api/sandbox":
			w.Write([]byte(`[{"id":"sbx-e2e","state":"started"}]`))
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	userKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(crypto.FromECDSA(userKey))

	out, err := runUser(t, "list", "--api", srv.URL, "--key", key, "--tls-pin", "0x"+pin)
	if err != nil || !strings.Contains(out, "sbx-e2e") {
		t.Fatalf("list with the right pin: %v\n%s", err, out)
	}

	_, other := brokerTLSCert(t)
	out, err = runUser(t, "list", "--api", srv.URL, "--key", key, "--tls-pin", other)
	if err == nil || !strings.Contains(out, "the server's TLS key is not the pinned one") {
		t.Fatalf("list with a wrong pin said: %v\n%s", err, out)
	}

	out, err = runUser(t, "list", "--api", srv.URL, "--key", key)
	if err == nil || !strings.Contains(out, "--tls-pin") {
		t.Fatalf("list without a pin did not explain the flag: %v\n%s", err, out)
	}
}

type recording struct {
	mu     sync.Mutex
	bodies map[string]string
	paths  []string
}

func (r *recording) createBody() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.bodies["create"]
	return b, ok
}

func (r *recording) createPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

func (r *recording) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths = nil
}

func recordingProvider(t *testing.T) (*httptest.Server, *recording) {
	t.Helper()
	rec := &recording{bodies: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.paths = append(rec.paths, r.Method+" "+r.URL.Path)
		snapshot := r.URL.Path == "/api/sandbox" && r.Method == http.MethodPost
		rec.mu.Unlock()
		switch {
		case r.URL.Path == "/api/info":
			w.Write([]byte(`{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"}`))
		case snapshot:
			b, _ := io.ReadAll(r.Body)
			rec.mu.Lock()
			rec.bodies["create"] = string(b)
			rec.mu.Unlock()
			w.Write([]byte(`{"id":"sbx-plain"}`))
		case r.URL.Path == "/api/sandbox/sbx-plain" && r.Method == http.MethodDelete:
			w.Write([]byte(`{}`))
		case r.URL.Path == "/api/sandbox/sbx-202" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"id":"sbx-202","state":"deleting"}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func jsonBodyOf(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("the create body is not JSON: %v\n%s", err, raw)
	}
	return m
}

func TestCreateSendsExactlyTheFieldsItsFlagsName(t *testing.T) {
	userKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(crypto.FromECDSA(userKey))
	srv, rec := recordingProvider(t)
	base := []string{"create", "--api", srv.URL, "--key", key, "--snapshot", "agentdna-base"}

	out, err := runUser(t, append(base,
		"--provider-app", "app-2", "--providers", "a,b", "--max-hourly-usd", "0.1", "--size", "2,4,10")...)
	if err != nil {
		t.Fatalf("create with every flag: %v\n%s", err, out)
	}
	body, _ := rec.createBody()
	got := jsonBodyOf(t, body)
	want := map[string]any{"snapshot": "agentdna-base", "provider_app_id": "app-2",
		"providers": []any{"a", "b"}, "max_hourly_micros": float64(100000),
		"size": map[string]any{"cpu": float64(2), "mem_gb": float64(4), "disk_gb": float64(10)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the create body was %v, want %v", got, want)
	}

	for name, args := range map[string][]string{
		"provider-app":     {"--provider-app", "app-9"},
		"providers":        {"--providers", "a"},
		"max-hourly":       {"--max-hourly-usd", "1.5"},
		"size":             {"--size", "1,2,3"},
		"no-broker-fields": {},
	} {
		out, err := runUser(t, append(append([]string{}, base...), args...)...)
		if err != nil {
			t.Fatalf("create with %v: %v\n%s", args, err, out)
		}
		body, _ := rec.createBody()
		var want map[string]any
		switch name {
		case "provider-app":
			want = map[string]any{"snapshot": "agentdna-base", "provider_app_id": "app-9"}
		case "providers":
			want = map[string]any{"snapshot": "agentdna-base", "providers": []any{"a"}}
		case "max-hourly":
			want = map[string]any{"snapshot": "agentdna-base", "max_hourly_micros": float64(1500000)}
		case "size":
			want = map[string]any{"snapshot": "agentdna-base", "size": map[string]any{"cpu": float64(1), "mem_gb": float64(2), "disk_gb": float64(3)}}
		default:
			want = map[string]any{"snapshot": "agentdna-base"}
		}
		if got := jsonBodyOf(t, body); !reflect.DeepEqual(got, want) {
			t.Fatalf("create with %v sent %v, want %v", args, got, want)
		}
	}

	for _, bad := range [][]string{
		{"--max-hourly-usd", "0"},
		{"--max-hourly-usd", "-0.5"},
		{"--max-hourly-usd", "0.0000001"},
		{"--max-hourly-usd", "abc"},
		{"--size", "2,4"},
		{"--size", "0,4,10"},
	} {
		rec.clear()
		out, err := runUser(t, append(append([]string{}, base...), bad...)...)
		if err == nil {
			t.Fatalf("create with %v was accepted: %s", bad, out)
		}
		for _, seen := range rec.createPaths() {
			if seen == "POST /api/sandbox" {
				t.Fatalf("create with %v was refused only after a request was sent", bad)
			}
		}
	}
}

func TestTheUserCommandLinePrintsWhatABrokerCreateChose(t *testing.T) {
	w := newWorld(t)
	key := hex.EncodeToString(crypto.FromECDSA(w.userKey))
	out, err := runUser(t, "create", "--api", w.url, "--key", key, "--snapshot", "agentdna-base", "--name", "agent-7")
	if err != nil {
		t.Fatalf("create through the broker: %v\n%s", err, out)
	}
	for _, want := range []string{"Provider prov-1, $0.0378 per hour", "Created sandbox:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("a create through the broker printed %q, want %q in:\n%s", out, want, out)
		}
	}
}

func TestTheUserCommandLinePrintsTheFourCreateAndDeleteOutputs(t *testing.T) {
	userKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(crypto.FromECDSA(userKey))
	srv, _ := recordingProvider(t)

	out, err := runUser(t, "create", "--api", srv.URL, "--key", key, "--snapshot", "agentdna-base")
	if err != nil {
		t.Fatalf("a provider create: %v\n%s", err, out)
	}
	if strings.Contains(out, "Provider ") || !strings.Contains(out, "Created sandbox:") || !strings.Contains(out, "sbx-plain") {
		t.Fatalf("a create without the broker's fields printed:\n%s", out)
	}

	out, err = runUser(t, "delete", "--api", srv.URL, "--key", key, "--id", "sbx-202")
	if err != nil {
		t.Fatalf("a 202 delete: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Deleting sandbox sbx-202: the provider has not confirmed it yet") {
		t.Fatalf("a 202 delete printed:\n%s", out)
	}

	out, err = runUser(t, "delete", "--api", srv.URL, "--key", key, "--id", "sbx-plain")
	if err != nil {
		t.Fatalf("a confirmed delete: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Deleted sandbox sbx-plain") {
		t.Fatalf("a confirmed delete printed:\n%s", out)
	}
}

func listingsWorld(t *testing.T) string {
	t.Helper()
	store, err := acctbroker.OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	rated := appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}
	cheaper := appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}
	seed := func(appID string, state acctbroker.ListingState, rate appauth.Rate, note string, sealedOnly bool) {
		l := &acctbroker.Listing{AppID: appID,
			URL:         "https://" + appID,
			State:       state,
			Admission:   acctbroker.AdmissionAdmitted,
			Suspended:   state == acctbroker.ListingSuspended,
			Rate:        rate,
			SealedOnly:  sealedOnly,
			RefreshNote: note,
			CreatedAt:   now,
			UpdatedAt:   now}
		if err := store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		row, err := store.GetListing(context.Background(), appID)
		if err != nil {
			t.Fatal(err)
		}
		w := acctbroker.CheckWrite{
			URL: row.URL, Owner: row.Owner, Payout: row.Payout, Region: row.Region,
			Rate: row.Rate, SealedOnly: row.SealedOnly, BrokerAppID: row.BrokerAppID,
			Code: row.Code, CodeNote: row.CodeNote, CodeApproved: row.CodeApproved,
			RunningCode: row.RunningCode, CodeReadAt: row.CodeReadAt,
			Note: note, CheckedAt: row.CheckedAt, State: row.State, Suspended: row.Suspended,
			Admission: row.Admission,
		}
		stored, err := store.WriteCheck(context.Background(), appID, row.Version, w)
		if err != nil || !stored {
			t.Fatalf("the note of %s did not take: %v %v", appID, stored, err)
		}
	}
	seed("prov-1", acctbroker.ListingListed, rated, "", false)
	seed("prov-2", acctbroker.ListingListed, cheaper, "", true)
	seed("prov-3", acctbroker.ListingSuspended, rated, "the registry lookup failed", false)
	snaps := map[string][]acctbroker.SnapshotSize{
		"prov-1": {
			{Name: "s-small", State: "active", CPU: 1, MemGB: 2, DiskGB: 10},
			{Name: "s-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10},
		},
		"prov-2": {{Name: "s-big", State: "active", CPU: 4, MemGB: 8, DiskGB: 50}},
	}
	for appID, list := range snaps {
		if _, err := store.ReplaceProviderSnapshots(context.Background(), appID, list); err != nil {
			t.Fatal(err)
		}
	}
	broker := acctbroker.NewBroker(store, "broker-1", nil, nil, nil, nil, time.Now)
	srv := httptest.NewServer(broker.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTheUserCommandLineExplainsTheErrorsAPersonCanActOn(t *testing.T) {
	userKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(crypto.FromECDSA(userKey))
	tests := []struct {
		status int
		body   string
		says   []string
	}{
		{401, `{"error":"unauthorized"}`, []string{"the signature was not accepted", "check the clock", "(unauthorized)"}},
		{403, `{"error":"unknown_key"}`, []string{"this wallet has no 0G account: open one with it, or add it to yours", "(unknown_key)"}},
		{403, `{"error":"key_not_usable"}`, []string{"expired, suspended", "(key_not_usable)"}},
		{409, `{"error":"no_provider","excluded":{"snapshot":2,"providers":1}}`, []string{"no provider can serve this create", "providers=1, snapshot=2"}},
		{409, `{"error":"size_mismatch"}`, []string{"different size than ordered", "(size_mismatch)"}},
		{409, `{"error":"rate_mismatch"}`, []string{"read listings again", "(rate_mismatch)"}},
		{502, `{"error":"provider_unreachable"}`, []string{"the provider cannot be reached", "(provider_unreachable)"}},
		{503, `{"error":"account_unavailable"}`, []string{"try again later", "(account_unavailable)"}},
		{504, `{"error":"create_unanswered"}`, []string{"look at list in a few minutes", "removed by the broker", "(create_unanswered)"}},
		{500, `{"error":"internal_error"}`, []string{"HTTP 500"}},
		{502, ``, []string{"HTTP 502"}},
	}
	for _, tc := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/info":
				w.Write([]byte(`{"provider_address":"0x47a8C0Ca5cCEC440b17fd859Dee6a72438aCc31e"}`))
			case "/api/sandbox":
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			default:
				w.Write([]byte(`{}`))
			}
		}))
		out, err := runUser(t, "list", "--api", srv.URL, "--key", key)
		srv.Close()
		if err == nil {
			t.Fatalf("%s: the call was not an error:\n%s", tc.body, out)
		}
		for _, want := range tc.says {
			if !strings.Contains(out, want) {
				t.Fatalf("the answer %q printed %q, want %q in:\n%s", tc.body, out, want, out)
			}
		}
	}
}

func TestTheUserCommandLineListsWhatABrokerOffers(t *testing.T) {
	url := listingsWorld(t)
	out, err := runUser(t, "listings", "--api", url)
	if err != nil {
		t.Fatalf("listings: %v\n%s", err, out)
	}
	want := []string{
		"prov-1  s-small  1 cpu  2 GB mem  10 GB disk  $0.0198 per hour",
		"prov-1  s-base  2 cpu  4 GB mem  10 GB disk  $0.0378 per hour",
		"prov-2  s-big  4 cpu  8 GB mem  50 GB disk  $0.0738 per hour  sealed only",
		"prov-3  suspended: the registry lookup failed",
	}
	for i, line := range want {
		if !strings.Contains(out, line) {
			t.Fatalf("line %d %q is missing from:\n%s", i, line, out)
		}
	}
	if strings.Index(out, want[0]) > strings.Index(out, want[1]) || strings.Index(out, want[1]) > strings.Index(out, want[2]) {
		t.Fatalf("the listings are not cheapest first:\n%s", out)
	}
}

func TestTheUserCommandLinePrintsTheListingsAnswerAsItIs(t *testing.T) {
	url := listingsWorld(t)
	out, err := runUser(t, "listings", "--api", url, "--json")
	if err != nil {
		t.Fatalf("listings --json: %v\n%s", err, out)
	}
	var answer struct {
		Listings []map[string]any `json:"listings"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &answer); err != nil {
		t.Fatalf("listings --json did not print the answer as it is:\n%s", out)
	}
	if len(answer.Listings) != 3 {
		t.Fatalf("listings --json printed %d providers, want 3:\n%s", len(answer.Listings), out)
	}
}

func TestListingsAgainstAProviderSaysItIsNotABroker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/listings" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	out, err := runUser(t, "listings", "--api", srv.URL)
	if err == nil || !strings.Contains(out, "is not an account broker") {
		t.Fatalf("listings against a provider: %v\n%s", err, out)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/listings" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv2.Close)
	out, err = runUser(t, "listings", "--api", srv2.URL)
	if err == nil || !strings.Contains(out, "is not an account broker") {
		t.Fatalf("listings against a refusing server: %v\n%s", err, out)
	}
}

func TestTheUserCommandLineWorksWithTheBroker(t *testing.T) {
	w := newWorld(t)
	for _, step := range []struct {
		args []string
		says string
	}{
		{args: []string{"create", "--snapshot", "agentdna-base", "--name", "agent-1"}, says: "sbx-e2e"},
		{args: []string{"list"}, says: "sbx-e2e"},
		{args: []string{"stop", "--id", "sbx-e2e"}, says: "Stopped"},
		{args: []string{"start", "--id", "sbx-e2e"}, says: "sbx-e2e"},
		{args: []string{"delete", "--id", "sbx-e2e"}, says: "Deleted"},
		{args: []string{"list"}, says: "No sandboxes."},
	} {
		args := append(step.args, "--api", w.url, "--key", hex.EncodeToString(crypto.FromECDSA(w.userKey)))
		out, err := runUser(t, args...)
		if err != nil || !strings.Contains(out, step.says) {
			t.Fatalf("user %s: %v\n%s", step.args[0], err, out)
		}
	}
}
