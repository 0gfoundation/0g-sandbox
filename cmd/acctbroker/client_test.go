package main_test

import (
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestTheUserCommandLineWorksWithTheBroker(t *testing.T) {
	w := newWorld(t)
	bin := filepath.Join(t.TempDir(), "user")
	if out, err := exec.Command("go", "build", "-o", bin, "../user").CombinedOutput(); err != nil {
		t.Fatalf("build the command line: %v\n%s", err, out)
	}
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
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), step.says) {
			t.Fatalf("user %s: %v\n%s", step.args[0], err, out)
		}
	}
}
