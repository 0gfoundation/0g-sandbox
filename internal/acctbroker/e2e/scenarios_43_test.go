package e2e_test

import (
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestS43TheCommandLineThroughBothPrograms(t *testing.T) {
	e := readyEnv(t)
	bin := filepath.Join(t.TempDir(), "user")
	if out, err := exec.Command("go", "build", "-o", bin, "../../../cmd/user").CombinedOutput(); err != nil {
		t.Fatalf("build the command line: %v\n%s", err, out)
	}
	run := func(says string, args ...string) {
		t.Helper()
		args = append(args, "--api", e.brokerURL(), "--key", hex.EncodeToString(crypto.FromECDSA(e.private.userKey)))
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), says) {
			t.Fatalf("user %s: %v\n%s", args[0], err, out)
		}
	}
	run("sbx-1", "create", "--snapshot", "snap-1", "--name", "from-the-command-line")
	e.runFor(3 * time.Minute)
	run("sbx-1", "list")
	run("Stopped", "stop", "--id", "sbx-1")
	if st := e.daytonaF.state("sbx-1"); st != "stopped" {
		t.Fatalf("after stop the sandbox is %q", st)
	}
	run("stopped", "list")
	run("sbx-1", "start", "--id", "sbx-1")
	run("Deleted", "delete", "--id", "sbx-1")
	run("No sandboxes.", "list")
	e.runFor(5 * time.Minute)
	if n, m, open := e.daytonaF.count(), e.unsettled(t), len(e.openOrders(t)); n != 0 || m != 0 || open != 0 {
		t.Fatalf("%d sandboxes, %d unsettled and %d open orders are left", n, m, open)
	}
	if billed := startBalance - e.balance(); billed <= 0 {
		t.Fatal("three minutes of a running sandbox must be billed")
	}
}
