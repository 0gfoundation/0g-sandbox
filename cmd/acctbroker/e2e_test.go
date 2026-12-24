package main_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "acctbroker")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func TestBinaryStartsWithFakeAndAnswersHealthz(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	port := fmt.Sprintf("%d", 18000+time.Now().UnixNano()%2000)
	devKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyHex := crypto.FromECDSA(devKey)
	keyHexStr := hex.EncodeToString(keyHex)
	accountJSON, err := json.Marshal(accountfake.File{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "account.json"), accountJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"BROKER_APP_ID=broker-1",
		"PORT="+port,
		"DB_PATH="+filepath.Join(dir, "db.sqlite"),
		"MOCK_TEE=true",
		"MOCK_APP_PRIVATE_KEY="+keyHexStr,
		"APP_SIGNERS=prov-1=0x0000000000000000000000000000000000000001",
		"ACCOUNT_FAKE_FILE="+filepath.Join(dir, "account.json"),
	)
	cmd.Stderr = io.Discard
	cmd.Stdout = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	deadline := time.Now().Add(60 * time.Second)
	ok := false
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://127.0.0.1:" + port + "/healthz")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 && strings.HasPrefix(string(body), "ok") {
				ok = true
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ok {
		t.Fatal("binary did not answer /healthz")
	}
}

type stubOwner func(ctx context.Context, appID string) (common.Address, error)

func (s stubOwner) AppOwner(ctx context.Context, appID string) (common.Address, error) {
	return s(ctx, appID)
}

type stubInfo func(ctx context.Context, url string, pins []string) (*acctbroker.ProviderInfo, error)

func (s stubInfo) FetchInfo(ctx context.Context, url string, pins []string) (*acctbroker.ProviderInfo, error) {
	return s(ctx, url, pins)
}

func (stubInfo) FetchSnapshots(ctx context.Context, url string, pins []string) ([]acctbroker.SnapshotSize, error) {
	return []acctbroker.SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}, nil
}

func signUser(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte, provider common.Address) map[string]string {
	t.Helper()
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  time.Now().Add(2 * time.Minute).Unix(),
		"nonce":       uuid.NewString(),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(provider.Hex()),
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return map[string]string{
		"X-Wallet-Address":   strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

type world struct {
	broker    *acctbroker.Broker
	accounts  *accountfake.Client
	url       string
	provApp   string
	provKey   *ecdsa.PrivateKey
	userKey   *ecdsa.PrivateKey
	brokerKey *ecdsa.PrivateKey
	rate      appauth.Rate
	orderID   atomic.Value
	now       time.Time
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{now: time.Now()}
	dir := t.TempDir()
	store, err := acctbroker.OpenSQLite(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	brokerKey, _ := crypto.GenerateKey()
	ownerKey, _ := crypto.GenerateKey()
	provKey, _ := crypto.GenerateKey()
	userKey, _ := crypto.GenerateKey()
	provApp := "prov-1"
	userAddr := strings.ToLower(crypto.PubkeyToAddress(userKey.PublicKey).Hex())
	ownerAddr := strings.ToLower(crypto.PubkeyToAddress(ownerKey.PublicKey).Hex())
	provSigner := crypto.PubkeyToAddress(provKey.PublicKey).Hex()

	resolver, err := appauth.NewStaticResolver(provApp + "=" + provSigner)
	if err != nil {
		t.Fatal(err)
	}
	rate := appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}

	w.orderID.Store("")
	const sandbox = `{"id":"sbx-e2e","cpu":2,"memory":4,"disk":10,"state":"started"}`
	prov := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/info":
			rw.Write([]byte(`{"sealed_only":false,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":1000,"mem_gb_ksec_micros":2000,"disk_gb_kmin_micros":3000}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/sandbox":
			var msg struct {
				Payload struct {
					OrderID string `json:"order_id"`
				} `json:"payload"`
			}
			rawMsg, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-App-Signed-Message"))
			json.Unmarshal(rawMsg, &msg)
			w.orderID.Store(msg.Payload.OrderID)
			rw.Write([]byte(sandbox))
		case r.Method == http.MethodGet && r.URL.Path == "/api/sandbox":
			rw.Write([]byte("[" + sandbox + "]"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/sandbox/sbx-e2e":
			rw.Write([]byte(sandbox))
		default:
			rw.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(prov.Close)

	fakePath := filepath.Join(dir, "account.json")
	rawFile, err := json.Marshal(accountfake.File{
		Keys: map[string]accountfake.KeyEntry{
			userAddr: {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
		},
		Balances: map[string]int64{"acc-1": 1000000000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakePath, rawFile, 0o644); err != nil {
		t.Fatal(err)
	}
	accounts, err := accountfake.Load(fakePath)
	if err != nil {
		t.Fatal(err)
	}

	owners := stubOwner(func(ctx context.Context, appID string) (common.Address, error) {
		return common.HexToAddress(ownerAddr), nil
	})
	info := stubInfo(func(ctx context.Context, url string, pins []string) (*acctbroker.ProviderInfo, error) {
		return &acctbroker.ProviderInfo{BrokerAppID: "broker-1", Rate: rate}, nil
	})
	br := acctbroker.NewBroker(store, "broker-1", 16602, "0x1234567890123456789012345678901234567890",
		resolver, owners, info, accounts, func() time.Time { return w.now })
	br.SetKeys(brokerKey, crypto.PubkeyToAddress(brokerKey.PublicKey))
	br.SetNonces(acctbroker.NewAppNonceStore(store), acctbroker.NewUserNonceStore(store))
	br.SetOrderIDs(uuid.NewString)
	br.SetInsecureListings(true)
	br.SetGateway(acctbroker.NewGateway(brokerKey, "broker-1", false))

	srv := httptest.NewServer(br.Handler())
	t.Cleanup(srv.Close)

	adminKey, _ := crypto.GenerateKey()
	br.AdminAddresses = []common.Address{crypto.PubkeyToAddress(adminKey.PublicKey)}
	br.CodeUnchecked = true

	checkinBody, _ := json.Marshal(map[string]any{"url": prov.URL})
	checkinHdrs, err := appauth.Sign(provKey, provApp, "broker-1", http.MethodPost, "/v1/checkin", checkinBody, nil, w.now)
	if err != nil {
		t.Fatal(err)
	}
	checkinReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/checkin", bytes.NewReader(checkinBody))
	for k, v := range checkinHdrs {
		checkinReq.Header.Set(k, v)
	}
	checkinResp, err := http.DefaultClient.Do(checkinReq)
	if err != nil {
		t.Fatal(err)
	}
	checkinRaw, _ := io.ReadAll(checkinResp.Body)
	checkinResp.Body.Close()
	if checkinResp.StatusCode != http.StatusOK {
		t.Fatalf("check-in: %d %s", checkinResp.StatusCode, checkinRaw)
	}
	var checkinAnswer struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(checkinRaw, &checkinAnswer); err != nil || checkinAnswer.State != "pending" {
		t.Fatalf("check-in answer %s", checkinRaw)
	}

	admitBody, _ := json.Marshal(map[string]any{"owner": ownerAddr})
	admitPath := "/v1/admin/providers/" + provApp + "/admit"
	admitHdrs := signUser(t, adminKey, http.MethodPost, admitPath, admitBody, crypto.PubkeyToAddress(brokerKey.PublicKey))
	admitReq, _ := http.NewRequest(http.MethodPost, srv.URL+admitPath, bytes.NewReader(admitBody))
	for k, v := range admitHdrs {
		admitReq.Header.Set(k, v)
	}
	admitResp, err := http.DefaultClient.Do(admitReq)
	if err != nil {
		t.Fatal(err)
	}
	admitRaw, _ := io.ReadAll(admitResp.Body)
	admitResp.Body.Close()
	if admitResp.StatusCode != http.StatusOK {
		t.Fatalf("admit: %d %s", admitResp.StatusCode, admitRaw)
	}
	var admitted struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(admitRaw, &admitted); err != nil || admitted.State != "listed" {
		t.Fatalf("admit answer %s", admitRaw)
	}

	w.broker, w.accounts, w.url, w.provApp, w.rate = br, accounts, srv.URL, provApp, rate
	w.provKey, w.userKey, w.brokerKey = provKey, userKey, brokerKey
	return w
}

func TestEndToEndWithFake(t *testing.T) {
	w := newWorld(t)
	create := map[string]any{"snapshot": "agentdna-base", "name": "agent-1"}
	createRaw, _ := json.Marshal(create)
	userDo := func(method, path string, in []byte) (int, []byte) {
		r, _ := http.NewRequest(method, w.url+path, bytes.NewReader(in))
		for k, v := range signUser(t, w.userKey, method, path, in, crypto.PubkeyToAddress(w.brokerKey.PublicKey)) {
			r.Header.Set(k, v)
		}
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	code, createResp := userDo(http.MethodPost, "/api/sandbox", createRaw)
	if code != 200 {
		t.Fatalf("create: %d %s", code, createResp)
	}
	ord, ok := w.orderID.Load().(string)
	if !ok || ord == "" {
		t.Fatal("provider did not see the order id")
	}

	total := int64(0)
	w.now = w.now.Add(4 * time.Minute)
	firstWhole := w.now.Unix()/60*60 - 180 // of the minute of the create only the seconds after it are charged
	for i := int64(0); i < 3; i++ {
		windowStart := firstWhole + i*60
		report := map[string]any{
			"window_start": windowStart,
			"window_end":   windowStart + 60,
			"items": []map[string]any{
				{"sandbox_id": "sbx-e2e", "order_id": ord, "account_id": "acc-1",
					"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 45, "present": true, "closed": false},
			},
		}
		reportRaw, _ := json.Marshal(report)
		headers, err := appauth.Sign(w.provKey, w.provApp, "broker-1", http.MethodPost, "/v1/usage", reportRaw, nil, w.now)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := http.NewRequest(http.MethodPost, w.url+"/v1/usage", bytes.NewReader(reportRaw))
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("usage %d: %s", resp.StatusCode, respBody)
		}
		total += appauth.Amount(2*45*1000, w.rate.CPUKSecMicros) +
			appauth.Amount(4*45*1000, w.rate.MemGBKSecMicros) +
			appauth.Amount(10*1000, w.rate.DiskGBKMinMicros)
	}

	if err := w.broker.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if bal := w.accounts.Balance("acc-1"); bal != 1000000000-total {
		t.Fatalf("balance = %d, want %d (charged %d)", bal, 1000000000-total, total)
	}
}
