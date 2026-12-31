package main_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestR5SigtermStopsTheLoopsAndExitsCleanly(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	port := fmt.Sprintf("%d", 22000+time.Now().UnixNano()%2000)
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
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	healthy := false
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://127.0.0.1:" + port + "/healthz")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 && strings.HasPrefix(string(body), "ok") {
				healthy = true
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !healthy {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal("binary never answered /healthz")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				t.Fatalf("SIGTERM ended the process with exit code %d, want 0", exitErr.ExitCode())
			}
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatal("the process did not exit after SIGTERM")
	}
}
