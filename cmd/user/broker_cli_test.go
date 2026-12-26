package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

type cliAccounts struct {
	key acctbroker.Key
}

func (a *cliAccounts) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	if a.key.KeyID != strings.ToLower(address) {
		return acctbroker.Key{}, fmt.Errorf("unknown key")
	}
	return a.key, nil
}

func (a *cliAccounts) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	return acctbroker.Verdict{Serve: true}, nil
}

func (a *cliAccounts) Verdicts(ctx context.Context, entries []acctbroker.VerdictEntry) ([]acctbroker.VerdictAnswer, error) {
	return verdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *cliAccounts) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) ([]acctbroker.ItemOutcome, []acctbroker.Verdict, error) {
	return nil, nil, nil
}

func (a *cliAccounts) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	return nil, "", nil
}

func (a *cliAccounts) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

type cliFixture struct {
	brokerURL string
	sandboxID string
	keyHex    string
	cleanup   func()
}

func newCLIFixture(t *testing.T) *cliFixture {
	t.Helper()
	return newCLIFixtureAt(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/ssh-access"):
			w.Write([]byte(`{"token":"tok-cli","expiresAt":"2030-01-01T00:00:00Z","sshCommand":"ssh -p 2222 tok-cli@host.example.com"}`))
		case strings.HasSuffix(r.URL.Path, "/process/execute"):
			w.Write([]byte(`{"exitCode":0,"result":"hi from the sandbox"}`))
		default:
			w.Write([]byte(`{"ok":true,"files":[]}`))
		}
	})
}

func newCLIFixtureAt(t *testing.T, answer http.HandlerFunc) *cliFixture {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "usercli")
	if err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(dir, "test.db")
	store, err := acctbroker.OpenSQLite(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	userKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyAddr := strings.ToLower(crypto.PubkeyToAddress(userKey.PublicKey).Hex())
	provider := httptest.NewServer(answer)
	brokerKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	br := &acctbroker.Broker{
		Store: store, AppID: "broker-cli",
		Accounts:      &cliAccounts{key: acctbroker.Key{AccountID: "acc-cli", PrincipalID: "pr-cli", KeyID: keyAddr, Products: []string{"sandbox"}}},
		Now:           time.Now,
		SignerAddress: crypto.PubkeyToAddress(brokerKey.PublicKey),
	}
	br.SetKeys(brokerKey, crypto.PubkeyToAddress(brokerKey.PublicKey))
	br.SetNonces(acctbroker.NewAppNonceStore(store), acctbroker.NewUserNonceStore(store))
	br.SetGateway(acctbroker.NewGateway(brokerKey, "broker-cli", false))
	now := time.Now().Unix()
	listing := &acctbroker.Listing{AppID: "prov-cli", URL: provider.URL,
		Owner: "0xowner", State: acctbroker.ListingListed,
		BrokerAppID: "broker-cli", FirstListedAt: now, CreatedAt: now, UpdatedAt: now,
		Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	if err := store.UpsertListing(context.Background(), listing); err != nil {
		t.Fatal(err)
	}
	sandboxID := "sbx-cli-1"
	order := &acctbroker.Order{ID: "ord-cli-1", ProviderAppID: "prov-cli", AccountID: "acc-cli", PrincipalID: "pr-cli",
		KeyID: keyAddr, CPU: 2, MemGB: 4, DiskGB: 10, Rate: listing.Rate,
		State: acctbroker.OrderPlacing, CreatedAt: now, UpdatedAt: now}
	if err := store.PlaceOrder(context.Background(), order, now+600, now, []byte(`{}`), []byte(`{}`), acctbroker.KeyState{}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetOrderOpen(context.Background(), order.ID, sandboxID, 2, 4, 10, listing.Rate, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	brokerSrv := httptest.NewServer(br.Handler())
	t.Cleanup(func() {
		brokerSrv.Close()
		provider.Close()
		store.Close()
		os.RemoveAll(dir)
	})
	return &cliFixture{brokerURL: brokerSrv.URL, sandboxID: sandboxID,
		keyHex:  hex.EncodeToString(crypto.FromECDSA(userKey)),
		cleanup: nil}
}

var (
	cliBinOnce sync.Once
	cliBinPath string
	cliBinErr  error
)

func cliBinary(t *testing.T) string {
	t.Helper()
	cliBinOnce.Do(func() {
		dir, err := os.MkdirTemp("/tmp", "usercli-bin")
		if err != nil {
			cliBinErr = err
			return
		}
		cliBinPath = filepath.Join(dir, "user")
		cmd := exec.Command("go", "build", "-o", cliBinPath, ".")
		cmd.Env = append(os.Environ(), "TMPDIR=/tmp", "GOTMPDIR=/tmp")
		out, err := cmd.CombinedOutput()
		if err != nil {
			cliBinErr = fmt.Errorf("go build: %v: %s", err, out)
		}
	})
	if cliBinErr != nil {
		t.Fatal(cliBinErr)
	}
	return cliBinPath
}

func runCLI(t *testing.T, f *cliFixture, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(cliBinary(t), args...)
	cmd.Env = append(os.Environ(), "TMPDIR=/tmp")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCLISSHAccessAgainstTheBroker(t *testing.T) {
	f := newCLIFixture(t)
	out, err := runCLI(t, f, "ssh-access", "--api", f.brokerURL, "--key", f.keyHex, "--id", f.sandboxID)
	if err != nil {
		t.Fatalf("ssh-access failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "ssh -p 2222 tok-cli@host.example.com") {
		t.Fatalf("the connect command did not arrive: %q", out)
	}
}

func TestCLIExecAgainstTheBroker(t *testing.T) {
	f := newCLIFixture(t)
	out, err := runCLI(t, f, "exec", "--api", f.brokerURL, "--key", f.keyHex, "--id", f.sandboxID, "--cmd", "echo hi", "--timeout", "10")
	if err != nil {
		t.Fatalf("exec failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "hi from the sandbox") {
		t.Fatalf("the command output did not arrive: %q", out)
	}
}

func TestCLIToolboxAgainstTheBroker(t *testing.T) {
	f := newCLIFixture(t)
	out, err := runCLI(t, f, "toolbox", "--api", f.brokerURL, "--key", f.keyHex, "--id", f.sandboxID, "--action", "files", "--method", "GET")
	if err != nil {
		t.Fatalf("toolbox failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, `"ok"`) || !strings.Contains(out, "true") {
		t.Fatalf("the toolbox answer did not arrive: %q", out)
	}
}

func TestCLIExplainsTheNewErrors(t *testing.T) {
	for _, tc := range []struct{ code, body, says string }{
		{"busy", `{"error":"busy"}`, "too many transfers into sandboxes at the moment, eight for one account: try again in a second"},
		{"provider_answer_invalid", `{"error":"provider_answer_invalid"}`, "the provider's ssh answer was not understood"},
		{"not_offered", `{"error":"not_offered"}`, "the broker does not offer this route"},
		{"too_slow", `{"error":"too_slow"}`, "waited too long for the rest of the request"},
	} {
		sentence, code, ok := userErrorSentence([]byte(tc.body))
		if !ok || code != tc.code {
			t.Errorf("%s: ok=%v code=%q", tc.body, ok, code)
			continue
		}
		if !strings.Contains(sentence, tc.says) {
			t.Errorf("%s said %q, want it to say %q", tc.body, sentence, tc.says)
		}
	}
}
