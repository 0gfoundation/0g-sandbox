package main_test

import (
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
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/ethereum/go-ethereum/crypto"
)

type r4SafeBuilder struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *r4SafeBuilder) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.Write(p)
}

func (b *r4SafeBuilder) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

func startBrokerForAlerts(t *testing.T, extraEnv ...string) string {
	t.Helper()
	bin := buildBinary(t)
	dir := t.TempDir()
	port := fmt.Sprintf("%d", 20000+time.Now().UnixNano()%2000)
	devKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyHexStr := hex.EncodeToString(crypto.FromECDSA(devKey))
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
	cmd.Env = append(cmd.Env, extraEnv...)
	stderr := &r4SafeBuilder{}
	cmd.Stderr = stderr
	cmd.Stdout = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://127.0.0.1:" + port + "/healthz")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 && strings.HasPrefix(string(body), "ok") {
				return stderr.String()
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("broker did not answer healthz; stderr:\n%s", stderr.String())
	return ""
}

func TestR4AlerterLogsOnceWhenUnconfigured(t *testing.T) {
	s := startBrokerForAlerts(t, "ALERT_WEBHOOK_URL=", "ALERT_DEDUP_WINDOW_SECS=0")
	n := strings.Count(s, "alert webhook not configured")
	if n != 1 {
		t.Fatalf("startup logged %d not-configured alerter lines, want exactly 1:\n%s", n, s)
	}
}

func TestR4AlerterWebhookConfiguredLogsAtStart(t *testing.T) {
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer hook.Close()
	s := startBrokerForAlerts(t, "ALERT_WEBHOOK_URL="+hook.URL)
	if !strings.Contains(s, "alert webhook configured") {
		t.Fatalf("a configured alert webhook did not log at start:\n%s", s)
	}
}
