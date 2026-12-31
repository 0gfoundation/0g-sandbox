package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accounthttp"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/tee/tapp_service"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
)

type fakeTapp struct {
	tapp_service.UnimplementedTappServiceServer
	mu            sync.Mutex
	secretKeySeen bool
	signerKey     *ecdsa.PrivateKey
	certPEM       string
	keyPEM        string
}

func (f *fakeTapp) GetAppSecretKey(ctx context.Context, req *tapp_service.GetAppSecretKeyRequest) (*tapp_service.GetAppSecretKeyResponse, error) {
	f.mu.Lock()
	f.secretKeySeen = true
	f.mu.Unlock()
	return &tapp_service.GetAppSecretKeyResponse{Success: false, Message: "the broker must not use the node key"}, nil
}

func (f *fakeTapp) GetAppSigner(ctx context.Context, req *tapp_service.GetAppSignerRequest) (*tapp_service.GetAppSignerResponse, error) {
	secret := crypto.FromECDSA(f.signerKey)
	pub := crypto.CompressPubkey(&f.signerKey.PublicKey)
	addr := crypto.PubkeyToAddress(f.signerKey.PublicKey)
	commitment := make([]byte, 32)
	commitment[31] = 1
	return &tapp_service.GetAppSignerResponse{
		Success: true, Secret: secret, PublicKey: pub, EthAddress: addr.Bytes(),
		KeySource: "kms", Derivation: "raw-scalar-v1",
		CommitmentScheme: "poseidon-bn254-4-v1", Commitment: commitment, MeasuredInEvidence: true,
	}, nil
}

func (f *fakeTapp) GetAppTlsCert(ctx context.Context, req *tapp_service.GetAppTlsCertRequest) (*tapp_service.GetAppTlsCertResponse, error) {
	return &tapp_service.GetAppTlsCertResponse{Success: true, CertPem: f.certPEM, KeyPem: f.keyPEM, KeySource: "kms"}, nil
}

func (f *fakeTapp) secretKeyCalls() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.secretKeySeen
}

func startFakeTapp(t *testing.T) (*fakeTapp, string) {
	t.Helper()
	signerKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "broker-app"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &certKey.PublicKey, certKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyDER, err := x509.MarshalECPrivateKey(certKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))

	fake := &fakeTapp{signerKey: signerKey, certPEM: certPEM, keyPEM: keyPEM}
	dir, err := os.MkdirTemp("", "tp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "t.sock")
	if len(sock) >= 100 {
		t.Fatalf("socket path %q is %d bytes", sock, len(sock))
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	tapp_service.RegisterTappServiceServer(srv, fake)
	go srv.Serve(ln)
	t.Cleanup(srv.Stop)
	return fake, sock
}

func accountFakeFile(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(accountfake.File{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "account.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func prodEnv(sock, dbPath, accounts string) map[string]string {
	return map[string]string{
		"BROKER_APP_ID":       "broker-1",
		"BACKEND_APP_NAME":    "broker-1",
		"BACKEND_TAPP_SOCKET": sock,
		"RPC_URL":             "https://rpc.invalid",
		"TAPP_REGISTRY":       "0x1111111111111111111111111111111111111111",
		"CHAIN_ID":            "16602",
		"DB_PATH":             dbPath,
		"ACCOUNT_FAKE_FILE":   accounts,
		"PORT":                "0",
	}
}

func approvedCodeFile(t *testing.T) string {
	t.Helper()
	raw := "{\"releases\":[{\"name\":\"provider 0.6.0\",\"compose_hash\":\"" + strings.Repeat("a", 96) +
		"\",\"images\":{\"sandbox\":\"sha256:" + strings.Repeat("b", 64) + "\"}}]}"
	path := filepath.Join(t.TempDir(), "approved.json")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func withEnv(t *testing.T, env map[string]string) func(string) string {
	t.Helper()
	for _, k := range []string{"BROKER_APP_ID", "BACKEND_APP_NAME", "BACKEND_TAPP_SOCKET", "RPC_URL", "TAPP_REGISTRY", "CHAIN_ID", "DB_PATH", "ACCOUNT_FAKE_FILE", "PORT", "MOCK_TEE", "MOCK_APP_PRIVATE_KEY", "MOCK_PROVIDER_PRIVATE_KEY", "APP_SIGNERS", "USAGE_KEEP_DAYS", "APPROVED_CODE_FILE", "AUTO_ADMIT", "ADMIN_ADDRESSES"} {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	return func(key string) string { return os.Getenv(key) }
}

func serveApp(t *testing.T, app *brokerApp) {
	t.Helper()
	go func() { app.serve() }()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		app.srv.Shutdown(shutdownCtx)
		app.CloseStores()
	})
}

func TestStartupProductionServesTLSWithAppSigner(t *testing.T) {
	fake, sock := startFakeTapp(t)
	env := prodEnv(sock, filepath.Join(t.TempDir(), "db.sqlite"), accountFakeFile(t))
	env["APPROVED_CODE_FILE"] = approvedCodeFile(t)
	getenv := withEnv(t, env)
	core, _ := observer.New(zap.InfoLevel)
	app, err := startupBroker(context.Background(), zap.New(core), getenv)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	serveApp(t, app)

	if app.broker.CodeReader == nil {
		t.Fatal("the broker has nobody to ask what a provider runs, so it can let nobody in")
	}
	if app.srv.TLSConfig == nil || app.srv.TLSConfig.MinVersion < tls.VersionTLS12 {
		t.Fatal("the broker must serve TLS 1.2 or later in production")
	}
	if app.srv.ReadHeaderTimeout != 10*time.Second || app.srv.ReadTimeout != 60*time.Second ||
		app.srv.IdleTimeout != 120*time.Second || app.srv.MaxHeaderBytes != 64<<10 {
		t.Fatalf("server limits wrong: header=%v read=%v idle=%v maxheader=%d",
			app.srv.ReadHeaderTimeout, app.srv.ReadTimeout, app.srv.IdleTimeout, app.srv.MaxHeaderBytes)
	}
	if app.srv.WriteTimeout != 10*time.Minute || app.srv.HTTP2 == nil || app.srv.HTTP2.WriteByteTimeout != 30*time.Second {
		t.Fatal("WriteTimeout must outlast a create that tries three providers for 2 minutes each, and a connection that takes no byte must end")
	}

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: certPool(fake.certPEM), MinVersion: tls.VersionTLS12},
	}, Timeout: 10 * time.Second}
	resp, err := client.Get(fmt.Sprintf("https://127.0.0.1%s/healthz", portOf(t, app.addr)))
	if err != nil {
		t.Fatalf("https healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("https healthz status %d", resp.StatusCode)
	}
	resp, err = client.Get(fmt.Sprintf("https://127.0.0.1%s/api/info", portOf(t, app.addr)))
	if err != nil {
		t.Fatalf("https info: %v", err)
	}
	defer resp.Body.Close()
	var info struct {
		Signer string `json:"signer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	want := crypto.PubkeyToAddress(fake.signerKey.PublicKey).Hex()
	if info.Signer != lowerHex(want) {
		t.Fatalf("/api/info signer = %s, want the app signer %s", info.Signer, lowerHex(want))
	}
	if fake.secretKeyCalls() {
		t.Fatal("startup called GetAppSecretKey (the node key); the broker must sign with its app signer")
	}
}

func TestStartupErrorsNameTheSetting(t *testing.T) {
	_, sock := startFakeTapp(t)
	base := func() map[string]string {
		return prodEnv(sock, filepath.Join(t.TempDir(), "db.sqlite"), accountFakeFile(t))
	}
	cases := []struct {
		name   string
		change func(env map[string]string)
		want   string
	}{
		{"app name differs", func(e map[string]string) { e["BACKEND_APP_NAME"] = "other-app" }, "BACKEND_APP_NAME"},
		{"tapp socket missing", func(e map[string]string) { e["BACKEND_TAPP_SOCKET"] = "" }, "BACKEND_TAPP_SOCKET"},
		{"rpc url missing", func(e map[string]string) { e["RPC_URL"] = "" }, "RPC_URL"},
		{"registry missing", func(e map[string]string) { e["TAPP_REGISTRY"] = "" }, "TAPP_REGISTRY"},
		{"mock tee on mainnet", func(e map[string]string) { e["CHAIN_ID"] = "16661"; e["MOCK_TEE"] = "true" }, "MOCK_TEE"},
		{"account fake file on mainnet", func(e map[string]string) { e["CHAIN_ID"] = "16661" }, "ACCOUNT_FAKE_FILE"},
		{"usage keep days not a whole number", func(e map[string]string) { e["USAGE_KEEP_DAYS"] = "7.5" }, "USAGE_KEEP_DAYS"},
		{"usage keep days below seven", func(e map[string]string) { e["USAGE_KEEP_DAYS"] = "6" }, "USAGE_KEEP_DAYS"},
		{"usage keep days above ten years", func(e map[string]string) { e["USAGE_KEEP_DAYS"] = "3651" }, "USAGE_KEEP_DAYS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := base()
			tc.change(env)
			getenv := withEnv(t, env)
			core, _ := observer.New(zap.InfoLevel)
			_, err := startupBroker(context.Background(), zap.New(core), getenv)
			if err == nil {
				t.Fatalf("startup succeeded, want an error naming %s", tc.want)
			}
			if !contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %s", err.Error(), tc.want)
			}
		})
	}
}

func TestStartupMockModeServesPlainHTTP(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"BROKER_APP_ID":        "broker-1",
		"DB_PATH":              filepath.Join(t.TempDir(), "db.sqlite"),
		"ACCOUNT_FAKE_FILE":    accountFakeFile(t),
		"MOCK_TEE":             "true",
		"MOCK_APP_PRIVATE_KEY": hexOf(crypto.FromECDSA(key)),
		"APP_SIGNERS":          "prov-1=0x0000000000000000000000000000000000000001",
		"PORT":                 "0",
	}
	getenv := withEnv(t, env)
	core, _ := observer.New(zap.InfoLevel)
	app, err := startupBroker(context.Background(), zap.New(core), getenv)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	if app.srv.TLSConfig != nil {
		t.Fatal("mock mode must serve plain HTTP")
	}
	if app.broker.UsageKeepDays != 30 {
		t.Fatalf("default USAGE_KEEP_DAYS = %d, want 30", app.broker.UsageKeepDays)
	}
	serveApp(t, app)
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1%s/healthz", portOf(t, app.addr)))
	if err != nil {
		t.Fatalf("http healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("http healthz status %d", resp.StatusCode)
	}
}

func TestUsageKeepDaysSettingIsAccepted(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"BROKER_APP_ID":        "broker-1",
		"DB_PATH":              filepath.Join(t.TempDir(), "db.sqlite"),
		"ACCOUNT_FAKE_FILE":    accountFakeFile(t),
		"MOCK_TEE":             "true",
		"MOCK_APP_PRIVATE_KEY": hexOf(crypto.FromECDSA(key)),
		"APP_SIGNERS":          "prov-1=0x0000000000000000000000000000000000000001",
		"PORT":                 "0",
		"USAGE_KEEP_DAYS":      "45",
	}
	getenv := withEnv(t, env)
	core, _ := observer.New(zap.InfoLevel)
	app, err := startupBroker(context.Background(), zap.New(core), getenv)
	if err != nil {
		t.Fatalf("startup with USAGE_KEEP_DAYS=45: %v", err)
	}
	if app.broker.UsageKeepDays != 45 {
		t.Fatalf("USAGE_KEEP_DAYS = %d, want 45", app.broker.UsageKeepDays)
	}
}

func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("addr %s: %v", addr, err)
	}
	return ":" + port
}

func certPool(certPEM string) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(certPEM))
	return pool
}

func hexOf(b []byte) string {
	const hexd = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, hexd[c>>4], hexd[c&0xf])
	}
	return string(out)
}

func lowerHex(s string) string {
	out := []byte(s)
	for i, c := range out {
		if c >= 'A' && c <= 'F' {
			out[i] = c + 32
		}
	}
	return string(out)
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

type cmdAlertRecorder struct {
	alerts []struct {
		kind     alert.Kind
		severity alert.Severity
	}
}

func (r *cmdAlertRecorder) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity, message string, details map[string]any) {
	r.alerts = append(r.alerts, struct {
		kind     alert.Kind
		severity alert.Severity
	}{kind, severity})
}

type cmdPanicGateway struct{}

func (g cmdPanicGateway) Forward(ctx context.Context, l *acctbroker.Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	panic("gateway panic")
}

func TestStartupPipesTheBrokerLogsToTheLogger(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"BROKER_APP_ID":        "broker-1",
		"DB_PATH":              filepath.Join(t.TempDir(), "db.sqlite"),
		"ACCOUNT_FAKE_FILE":    accountFakeFile(t),
		"MOCK_TEE":             "true",
		"MOCK_APP_PRIVATE_KEY": hexOf(crypto.FromECDSA(key)),
		"APP_SIGNERS":          "prov-1=0x0000000000000000000000000000000000000001",
		"PORT":                 "0",
	}
	getenv := withEnv(t, env)
	core, logs := observer.New(zap.ErrorLevel)
	app, err := startupBroker(context.Background(), zap.New(core), getenv)
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	t.Cleanup(func() { app.restoreGlobals(); zap.ReplaceGlobals(zap.NewNop()) })
	serveApp(t, app)

	now := time.Now()
	l := &acctbroker.Listing{AppID: "prov-1",
		URL:         "https://prov.invalid",
		Owner:       "0xowner",
		State:       acctbroker.ListingListed,
		SealedOnly:  false,
		BrokerAppID: "broker-1",
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix()}
	if err := app.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if err := app.store.CreateOrder(context.Background(), &acctbroker.Order{ID: "ord-c1", ProviderAppID: "prov-1",
		SandboxID: "sbx-c1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-1", CPU: 1, MemGB: 1, DiskGB: 1,
		State: acctbroker.OrderOpen, CreatedAt: now.Unix(), UpdatedAt: now.Unix(), OpenedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := app.store.EnqueueProviderDelete(context.Background(), "ord-c1", "prov-1", "sbx-c1", []byte(`{}`), now.Unix()); err != nil {
		t.Fatal(err)
	}
	app.broker.SetGateway(cmdPanicGateway{})
	if err := app.broker.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := logs.FilterMessage("a provider delete worker panicked; the delete is retried on its next schedule").Len(); n == 0 {
		t.Fatal("no line from internal/acctbroker reached the logger; the broker's own package logs are dropped")
	}
}

func mockEnv(t *testing.T) map[string]string {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"BROKER_APP_ID":        "broker-1",
		"DB_PATH":              filepath.Join(t.TempDir(), "db.sqlite"),
		"MOCK_TEE":             "true",
		"MOCK_APP_PRIVATE_KEY": hexOf(crypto.FromECDSA(key)),
		"APP_SIGNERS":          "prov-1=0x0000000000000000000000000000000000000001",
		"PORT":                 "0",
	}
}

func TestStartupAccountURLOrFakeFile(t *testing.T) {
	t.Run("neither", func(t *testing.T) {
		env := mockEnv(t)
		delete(env, "ACCOUNT_FAKE_FILE")
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		_, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err == nil {
			t.Fatal("startup without any account service passed")
		}
		if !strings.Contains(err.Error(), "ACCOUNT_URL") || !strings.Contains(err.Error(), "ACCOUNT_FAKE_FILE") {
			t.Fatalf("the error does not name both settings: %v", err)
		}
	})
	t.Run("both", func(t *testing.T) {
		env := mockEnv(t)
		env["ACCOUNT_FAKE_FILE"] = accountFakeFile(t)
		env["ACCOUNT_URL"] = "https://account.example"
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		_, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err == nil {
			t.Fatal("startup with both passed")
		}
		if !strings.Contains(err.Error(), "ACCOUNT_URL") || !strings.Contains(err.Error(), "ACCOUNT_FAKE_FILE") {
			t.Fatalf("the error does not name both settings: %v", err)
		}
	})
	t.Run("the URL alone", func(t *testing.T) {
		env := mockEnv(t)
		env["ACCOUNT_URL"] = "https://account.example"
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		app, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err != nil {
			t.Fatalf("startup with ACCOUNT_URL alone: %v", err)
		}
		t.Cleanup(func() { app.CloseStores() })
		if app.httpAccounts == nil {
			t.Fatal("the broker started no account client")
		}
		if app.broker.MaxItemAge != 604800 || app.broker.AccountStaleSecs != 0 {
			t.Fatalf("the defaults changed: %d %d", app.broker.MaxItemAge, app.broker.AccountStaleSecs)
		}
	})
	t.Run("the fake file alone", func(t *testing.T) {
		env := mockEnv(t)
		env["ACCOUNT_FAKE_FILE"] = accountFakeFile(t)
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		app, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err != nil {
			t.Fatalf("startup with ACCOUNT_FAKE_FILE alone: %v", err)
		}
		t.Cleanup(func() { app.CloseStores() })
		if app.httpAccounts != nil {
			t.Fatal("the broker started an account client beside the fake file")
		}
	})
	t.Run("http without mock tee", func(t *testing.T) {
		_, sock := startFakeTapp(t)
		env := prodEnv(sock, filepath.Join(t.TempDir(), "db.sqlite"), "")
		delete(env, "ACCOUNT_FAKE_FILE")
		env["APPROVED_CODE_FILE"] = approvedCodeFile(t)
		env["ACCOUNT_URL"] = "http://127.0.0.1:9090"
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		_, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err == nil {
			t.Fatal("startup with http:// in production passed")
		}
		if !strings.Contains(err.Error(), "ACCOUNT_URL") {
			t.Fatalf("the error does not name ACCOUNT_URL: %v", err)
		}
	})
	t.Run("http with mock tee", func(t *testing.T) {
		env := mockEnv(t)
		env["ACCOUNT_URL"] = "http://127.0.0.1:9090"
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		app, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err != nil {
			t.Fatalf("startup with http:// in mock mode: %v", err)
		}
		t.Cleanup(func() { app.CloseStores() })
		if app.httpAccounts == nil {
			t.Fatal("the broker started no account client")
		}
	})
	t.Run("a URL the rule refuses", func(t *testing.T) {
		env := mockEnv(t)
		env["ACCOUNT_URL"] = "https://hunter:swordfish@account.example:8443/root?x=1"
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		_, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err == nil {
			t.Fatal("startup with a wrong ACCOUNT_URL passed")
		}
		for _, secret := range []string{"hunter", "swordfish", "account.example", "8443"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("the error names the URL's %q part: %v", secret, err)
			}
		}
		if !strings.Contains(err.Error(), "ACCOUNT_URL") {
			t.Fatalf("the error does not name ACCOUNT_URL: %v", err)
		}
	})
}

func TestStartupAccountSecondsSettings(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		check func(t *testing.T, app *brokerApp)
		err   string
	}{
		{name: "bad item age", err: "ACCOUNT_MAX_ITEM_AGE_SECS",
			env: map[string]string{"ACCOUNT_MAX_ITEM_AGE_SECS": "7.5"}},
		{name: "item age below the range", err: "ACCOUNT_MAX_ITEM_AGE_SECS",
			env: map[string]string{"ACCOUNT_MAX_ITEM_AGE_SECS": "3599"}},
		{name: "item age above the range", err: "ACCOUNT_MAX_ITEM_AGE_SECS",
			env: map[string]string{"ACCOUNT_MAX_ITEM_AGE_SECS": "2592001"}},
		{name: "bad stale", err: "ACCOUNT_STALE_SECS",
			env: map[string]string{"ACCOUNT_STALE_SECS": "soon"}},
		{name: "stale below the range", err: "ACCOUNT_STALE_SECS",
			env: map[string]string{"ACCOUNT_STALE_SECS": "599"}},
		{name: "stale above the range", err: "ACCOUNT_STALE_SECS",
			env: map[string]string{"ACCOUNT_STALE_SECS": "604801"}},
		{name: "bad identity age", err: "IDENTITY_MAX_AGE_SECS",
			env: map[string]string{"IDENTITY_MAX_AGE_SECS": "a day"}},
		{name: "identity age below the range", err: "IDENTITY_MAX_AGE_SECS",
			env: map[string]string{"IDENTITY_MAX_AGE_SECS": "-1"}},
		{name: "identity age above the range", err: "IDENTITY_MAX_AGE_SECS",
			env: map[string]string{"IDENTITY_MAX_AGE_SECS": "604801"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := mockEnv(t)
			env["ACCOUNT_URL"] = "https://account.example"
			for k, v := range tc.env {
				env[k] = v
			}
			getenv := withEnv(t, env)
			core, _ := observer.New(zap.InfoLevel)
			_, err := startupBroker(context.Background(), zap.New(core), getenv)
			if err == nil {
				t.Fatalf("startup passed, want an error naming %s", tc.err)
			}
			if !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("the error %q does not name %s", err.Error(), tc.err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		env    map[string]string
		item   int64
		stale  int64
		age    int64
		setAge bool
	}{
		{name: "both", item: 3600, stale: 604800,
			env: map[string]string{"ACCOUNT_MAX_ITEM_AGE_SECS": "3600", "ACCOUNT_STALE_SECS": "604800"}, age: 86400},
		{name: "item age alone", item: 2592000, stale: 0,
			env: map[string]string{"ACCOUNT_MAX_ITEM_AGE_SECS": "2592000"}, age: 86400},
		{name: "stale alone", item: 604800, stale: 600,
			env: map[string]string{"ACCOUNT_STALE_SECS": "600"}, age: 86400},
		{name: "identity age at the top", item: 604800, stale: 0,
			env: map[string]string{"IDENTITY_MAX_AGE_SECS": "604800"}, age: 604800, setAge: true},
		{name: "identity age at zero", item: 604800, stale: 0,
			env: map[string]string{"IDENTITY_MAX_AGE_SECS": "0"}, age: 0, setAge: true},
	} {
		t.Run("sets "+tc.name, func(t *testing.T) {
			env := mockEnv(t)
			env["ACCOUNT_URL"] = "https://account.example"
			for k, v := range tc.env {
				env[k] = v
			}
			getenv := withEnv(t, env)
			core, _ := observer.New(zap.InfoLevel)
			app, err := startupBroker(context.Background(), zap.New(core), getenv)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { app.CloseStores() })
			if app.broker.MaxItemAge != tc.item || app.broker.AccountStaleSecs != tc.stale {
				t.Fatalf("the broker kept %d and %d", app.broker.MaxItemAge, app.broker.AccountStaleSecs)
			}
			_ = tc.setAge
			if app.broker.IdentityMaxAgeSecs != tc.age {
				t.Fatalf("the broker kept the identity age %d, want %d", app.broker.IdentityMaxAgeSecs, tc.age)
			}
		})
	}
}

func TestStartupMainnetTakesTheURLAndRefusesTheFakeFile(t *testing.T) {
	fake, sock := startFakeTapp(t)
	for _, tc := range []struct {
		name    string
		setEnv  func(e map[string]string)
		wantErr string
	}{
		{"the fake file", func(e map[string]string) { e["ACCOUNT_FAKE_FILE"] = accountFakeFile(t) },
			"ACCOUNT_FAKE_FILE"},
		{"the URL", func(e map[string]string) { e["ACCOUNT_URL"] = "https://account.example" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := prodEnv(sock, filepath.Join(t.TempDir(), "db.sqlite"), "")
			delete(env, "ACCOUNT_FAKE_FILE")
			env["CHAIN_ID"] = "16661"
			env["APPROVED_CODE_FILE"] = approvedCodeFile(t)
			tc.setEnv(env)
			getenv := withEnv(t, env)
			core, _ := observer.New(zap.InfoLevel)
			app, err := startupBroker(context.Background(), zap.New(core), getenv)
			if tc.wantErr != "" {
				if _, err := app, err; err == nil {
					t.Fatalf("mainnet startup passed with %s", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("the error does not name %s: %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { app.CloseStores() })
			if app.httpAccounts == nil {
				t.Fatal("the broker started no account client")
			}
		})
	}
	_ = fake
}

type recordingAlerter struct {
	mu     sync.Mutex
	alerts int
}

func (r *recordingAlerter) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity,
	message string, details map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts++
}

func TestTheRegistrationRefusalAlertsOnceAnHour(t *testing.T) {
	oldLate := accounthttp.RegisterRetryLate
	accounthttp.RegisterRetryLate = time.Millisecond
	t.Cleanup(func() { accounthttp.RegisterRetryLate = oldLate })
	env := mockEnv(t)
	url, attempts := refusedRegistrationServer(t)
	env["ACCOUNT_URL"] = url
	getenv := withEnv(t, env)
	core, _ := observer.New(zap.InfoLevel)
	app, err := startupBroker(context.Background(), zap.New(core), getenv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.CloseStores() })
	rec := &recordingAlerter{}
	app.broker.SetAlerter(rec)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil && atomic.LoadInt64(attempts) < 20 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	app.keepRegistered(ctx, zap.NewNop())
	if n := atomic.LoadInt64(attempts); n < 20 {
		t.Fatalf("only %d registrations were tried", n)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.alerts != 1 {
		t.Fatalf("%d alerts came out of %d refused attempts", rec.alerts, atomic.LoadInt64(attempts))
	}
}

func refusedRegistrationServer(t *testing.T) (string, *int64) {
	t.Helper()
	var attempts int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&attempts, 1)
		w.WriteHeader(404)
		w.Write([]byte(`{"error":{"code":"unknown_app","message":"who are you"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &attempts
}

func TestWhyTheBrokerIsNotRegisteredYetIsInTheLogOnce(t *testing.T) {
	oldSoon := accounthttp.RegisterRetrySoon
	accounthttp.RegisterRetrySoon = time.Millisecond
	t.Cleanup(func() { accounthttp.RegisterRetrySoon = oldSoon })
	env := mockEnv(t)
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) <= 20 {
			w.WriteHeader(403)
			w.Write([]byte(`{"error":{"code":"not_attested","message":"the scan has not seen it"}}`))
			return
		}
		w.WriteHeader(503)
		w.Write([]byte(`{"error":{"code":"tappscan_unavailable","message":"no scan"}}`))
	}))
	t.Cleanup(srv.Close)
	env["ACCOUNT_URL"] = srv.URL
	app, err := startupBroker(context.Background(), zap.NewNop(), withEnv(t, env))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.CloseStores() })
	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		app.keepRegistered(ctx, zap.New(core))
		close(done)
	}()
	for begun := time.Now(); asked.Load() < 40 && time.Since(begun) < 10*time.Second; {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	var said []string
	for _, l := range logs.FilterMessage("not registered with the account service yet").All() {
		said = append(said, fmt.Sprint(l.ContextMap()["error"]))
	}
	if len(said) != 2 || !strings.Contains(said[0], "not_attested") || !strings.Contains(said[1], "tappscan_unavailable") {
		t.Fatalf("after %d tries the log says %q, want each reason once", asked.Load(), said)
	}
	for _, l := range said {
		if strings.Contains(l, strings.TrimPrefix(srv.URL, "http://")) {
			t.Fatalf("the log names the address: %s", l)
		}
	}
}
