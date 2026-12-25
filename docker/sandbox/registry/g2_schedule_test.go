package registry

import (
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var fastSchedule = map[string]string{
	"REGISTRY_CLEANUP_HOURS":                "1",
	"REGISTRY_CLEANUP_CHECK_SECONDS":        "1",
	"REGISTRY_CLEANUP_FIRST_MINUTES":        "0",
	"REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS": "0",
}

func TestG2InvalidSettingStopsAtStart(t *testing.T) {
	t.Parallel()
	bad := []struct{ k, v string }{
		{"REGISTRY_CLEANUP_HOURS", "abc"},
		{"REGISTRY_CLEANUP_HOURS", "-1"},
		{"REGISTRY_CLEANUP_HOURS", "2.5"},
		{"REGISTRY_CLEANUP_HOURS", ""},
		{"REGISTRY_CLEANUP_HOURS", "08"},
		{"REGISTRY_CLEANUP_HOURS", "123456789"},
		{"REGISTRY_KEEP_BACKUPS", "0"},
		{"REGISTRY_KEEP_BACKUPS", "two"},
		{"REGISTRY_CLEANUP_FIRST_MINUTES", "x"},
		{"REGISTRY_SERVE_TICK", "09"},
	}
	for _, b := range bad {
		r := newReg(t, map[string]string{b.k: b.v})
		code := r.waitExit(t, 5*time.Second)
		if code == 0 {
			t.Fatalf("%s=%s: serve.sh accepted an invalid value and kept running; log:\n%s", b.k, b.v, r.log())
		}
		lines := strings.Split(strings.TrimSpace(r.log()), "\n")
		mentions := 0
		for _, l := range lines {
			if strings.Contains(l, b.k) {
				mentions++
			}
		}
		if len(lines) != 1 || mentions != 1 {
			t.Fatalf("%s=%s: want exactly one sentence naming %s, got %d lines mentioning it; log:\n%s", b.k, b.v, b.k, mentions, r.log())
		}
		r.assertNoLeftovers(t)
	}
}

func TestG2ZeroHoursNeverCleans(t *testing.T) {
	t.Parallel()
	env := map[string]string{"REGISTRY_CLEANUP_HOURS": "0", "REGISTRY_CLEANUP_CHECK_SECONDS": "1", "REGISTRY_CLEANUP_FIRST_MINUTES": "0"}
	r := newReg(t, env)
	r.waitHealthy(t, 15*time.Second)
	time.Sleep(2 * time.Second)
	if strings.Contains(r.log(), "cleanup") {
		t.Fatalf("REGISTRY_CLEANUP_HOURS=0 started a cleanup; log:\n%s", r.log())
	}
	if _, err := os.Stat(statePath(r)); err == nil {
		t.Fatalf("REGISTRY_CLEANUP_HOURS=0 wrote a cleanup state file")
	}
	r.sig(syscall.SIGTERM)
	r.waitExit(t, 5*time.Second)
}

func TestG2CleansWhenNoStateFile(t *testing.T) {
	t.Parallel()
	r := newReg(t, fastSchedule)
	r.waitHealthy(t, 15*time.Second)
	if !r.waitLogContains(t, "cleanup: starting", 8*time.Second) {
		t.Fatalf("no cleanup started although there is no state file; log:\n%s", r.log())
	}
	if !waitStateFile(r, 5*time.Second) {
		t.Fatalf("cleanup did not record its finish in the state file; log:\n%s", r.log())
	}
}

func TestG2CleansWhenStateFileOld(t *testing.T) {
	t.Parallel()
	r := newReg(t, nil)
	writeState(t, r, -2*time.Hour)
	r2 := restartReg(t, r, fastSchedule)
	r2.waitHealthy(t, 15*time.Second)
	if !r2.waitLogContains(t, "cleanup: starting", 8*time.Second) {
		t.Fatalf("no cleanup started although the last one is 2h old; log:\n%s", r2.log())
	}
}

func TestG2RestartsDoNotCleanAgainBeforeDue(t *testing.T) {
	t.Parallel()
	r := newReg(t, nil)
	writeState(t, r, -30*time.Minute)
	r2 := restartReg(t, r, fastSchedule)
	r2.waitHealthy(t, 15*time.Second)
	time.Sleep(2500 * time.Millisecond)
	if strings.Contains(r2.log(), "cleanup: starting") {
		t.Fatalf("cleanup ran although the last one is only 30 minutes old; log:\n%s", r2.log())
	}
	r3 := restartReg(t, r2, fastSchedule)
	r3.waitHealthy(t, 15*time.Second)
	time.Sleep(1500 * time.Millisecond)
	if strings.Contains(r3.log(), "cleanup: starting") {
		t.Fatalf("a restart cleaned again although not due; log:\n%s", r3.log())
	}
}

func TestG2NoCleanupInFirstMinutes(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"REGISTRY_CLEANUP_HOURS":                "1",
		"REGISTRY_CLEANUP_CHECK_SECONDS":        "1",
		"REGISTRY_CLEANUP_FIRST_MINUTES":        "3600",
		"REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS": "0",
	}
	r := newReg(t, env)
	r.waitHealthy(t, 15*time.Second)
	time.Sleep(2 * time.Second)
	if strings.Contains(r.log(), "cleanup: starting") {
		t.Fatalf("cleanup started inside the first-minutes grace; log:\n%s", r.log())
	}
}

func TestG2WaitsForUploadsToQuiet(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"REGISTRY_CLEANUP_HOURS":                "1",
		"REGISTRY_CLEANUP_CHECK_SECONDS":        "1",
		"REGISTRY_CLEANUP_FIRST_MINUTES":        "0",
		"REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS": "2",
		"REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS":  "30",
		"REGISTRY_CLEANUP_UPLOAD_POLL_SECONDS":  "1",
	}
	r := mkReg(t)
	up := r.uploadFile(t, "daytona/backup-11111111-2222-3333-4444-555555555555")
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	var stopTouch atomic.Bool
	go func() {
		for {
			if stopTouch.Load() {
				return
			}
			os.Chtimes(up, time.Now(), time.Now())
			time.Sleep(500 * time.Millisecond)
		}
	}()
	defer stopTouch.Store(true)
	time.Sleep(3 * time.Second)
	if strings.Contains(r.log(), "cleanup: starting") {
		t.Fatalf("cleanup started while an upload was active; log:\n%s", r.log())
	}
	stopTouch.Store(true)
	if !r.waitLogContains(t, "cleanup: starting", 8*time.Second) {
		t.Fatalf("cleanup never started after uploads went quiet; log:\n%s", r.log())
	}
}

func TestG2ProceedsAfterUploadWaitAnyway(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"REGISTRY_CLEANUP_HOURS":                "1",
		"REGISTRY_CLEANUP_CHECK_SECONDS":        "1",
		"REGISTRY_CLEANUP_FIRST_MINUTES":        "0",
		"REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS": "3600",
		"REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS":  "2",
		"REGISTRY_CLEANUP_UPLOAD_POLL_SECONDS":  "1",
	}
	r := mkReg(t)
	up := r.uploadFile(t, "daytona/backup-11111111-2222-3333-4444-555555555555")
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	var stopTouch atomic.Bool
	go func() {
		for {
			if stopTouch.Load() {
				return
			}
			os.Chtimes(up, time.Now(), time.Now())
			time.Sleep(500 * time.Millisecond)
		}
	}()
	defer stopTouch.Store(true)
	_ = up
	if !r.waitLogContains(t, "cleanup: starting", 12*time.Second) {
		t.Fatalf("cleanup never started although the upload wait was exceeded; log:\n%s", r.log())
	}
}
