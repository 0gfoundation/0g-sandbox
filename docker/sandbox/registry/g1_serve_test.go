package registry

import (
	"syscall"
	"testing"
	"time"
)

func TestG1ServesRegistry(t *testing.T) {
	r := newReg(t, nil)
	r.waitHealthy(t, 15*time.Second)
	if len(r.childProcs()) == 0 {
		t.Fatalf("no registry child process running under serve.sh")
	}
}

func TestG1ExitsWithChildExitCode(t *testing.T) {
	shim := writeShim(t, "#!/bin/sh\nsleep 1\nexit 42\n")
	r := newReg(t, map[string]string{"PATH": withPath(t, shim)})
	code := r.waitExit(t, 20*time.Second)
	if code != 42 {
		t.Fatalf("serve.sh exited %d, want 42 (the registry child's own exit code); log:\n%s", code, r.log())
	}
	r.assertNoLeftovers(t)
}

func TestG1TermWhileServingExitsFastWithChildCode(t *testing.T) {
	shim := writeShim(t, "#!/bin/sh\ntrap 'exit 7' TERM INT\nwhile :; do sleep 1; done\n")
	r := newReg(t, map[string]string{"PATH": withPath(t, shim)})
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	r.sig(syscall.SIGTERM)
	code := r.waitExit(t, 5*time.Second)
	if code != 7 {
		t.Fatalf("serve.sh exited %d on TERM, want 7 (the registry child's code); log:\n%s", code, r.log())
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("serve.sh took %s to end on TERM, want <5s", d)
	}
	r.assertNoLeftovers(t)
}

func TestG1IntWhileServingForwardsToChild(t *testing.T) {
	shim := writeShim(t, "#!/bin/sh\ntrap 'exit 9' TERM INT\nwhile :; do sleep 1; done\n")
	r := newReg(t, map[string]string{"PATH": withPath(t, shim)})
	time.Sleep(500 * time.Millisecond)
	r.sig(syscall.SIGINT)
	code := r.waitExit(t, 5*time.Second)
	if code != 9 {
		t.Fatalf("serve.sh exited %d on INT, want 9 (the registry child's code); log:\n%s", code, r.log())
	}
	r.assertNoLeftovers(t)
}

func TestG1RealRegistryTermEndsInTime(t *testing.T) {
	r := newReg(t, nil)
	r.waitHealthy(t, 15*time.Second)
	start := time.Now()
	r.sig(syscall.SIGTERM)
	code := r.waitExit(t, 5*time.Second)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("TERM on serving serve.sh took %s, want <5s", d)
	}
	if code != 143 {
		t.Fatalf("serve.sh exited %d on TERM, want 143 (the registry killed by TERM); log:\n%s", code, r.log())
	}
	r.assertNoLeftovers(t)
}
