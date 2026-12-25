package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

var fastCleanup = map[string]string{
	"REGISTRY_CLEANUP_HOURS":                "1",
	"REGISTRY_CLEANUP_CHECK_SECONDS":        "1",
	"REGISTRY_CLEANUP_FIRST_MINUTES":        "0",
	"REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS": "2",
	"REGISTRY_CLEANUP_UPLOAD_POLL_SECONDS":  "1",
	"REGISTRY_CLEANUP_TERM_WAIT_SECONDS":    "3",
	"REGISTRY_CLEANUP_START_WAIT_SECONDS":   "5",
	"REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS":   "15",
	"REGISTRY_CLEANUP_RETRY_SECONDS":        "5",
}

const (
	repoA = "daytona/backup-11111111-2222-3333-4444-555555555555"
	repoB = "daytona/backup-99999999-8888-7777-6666-555555555555"
	repoC = "daytona/backup-33333333-2222-3333-4444-555555555555"
	repoD = "daytona/backup-44444444-2222-3333-4444-555555555555"
)

var (
	tag1 = "2026-12-24T01-00-00-000Z"
	tag2 = "2026-12-24T02-00-00-000Z"
	tag3 = "2026-12-24T03-00-00-000Z"
	tag4 = "2026-12-24T04-00-00-000Z"
	tag5 = "2026-12-24T05-00-00-000Z"
	tag6 = "2026-12-24T06-00-00-000Z"
)

func (r *reg) url(path string) string {
	return "http://" + r.addr() + path
}

func (r *reg) tagsOf(t *testing.T, repo string) []string {
	t.Helper()
	body, err := httpGetBody(r.url("/v2/" + repo + "/tags/list"))
	if err != nil {
		t.Fatalf("tags/list for %s: %v; log:\n%s", repo, err, r.log())
	}
	var out struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("parsing tags/list %s: %v", body, err)
	}
	return out.Tags
}

func (r *reg) pullWhole(t *testing.T, repo, ref string) {
	t.Helper()
	img := r.pull(t, r.addr()+"/"+repo+":"+ref)
	if _, err := img.Digest(); err != nil {
		t.Fatalf("digest of %s:%s: %v", repo, ref, err)
	}
}

func (r *reg) waitDone(t *testing.T, timeout time.Duration) {
	t.Helper()
	if r.waitLogContains(t, "cleanup: done", timeout) {
		return
	}
	t.Fatalf("cleanup never finished; log:\n%s", r.log())
}

func layerDigest(t *testing.T, l v1.Layer) string {
	t.Helper()
	d, err := l.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d.Hex
}

func firstLayer(t *testing.T, img v1.Image) string {
	t.Helper()
	ls, err := img.Layers()
	if err != nil || len(ls) == 0 {
		t.Fatalf("layers of image: %v (%d)", err, len(ls))
	}
	return layerDigest(t, ls[0])
}

func TestG3RegistryDeathDuringQuietWaitEndsScript(t *testing.T) {
	t.Parallel()
	env := map[string]string{}
	for k, v := range fastCleanup {
		env[k] = v
	}
	env["REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS"] = "60"
	env["REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS"] = "600"
	r := mkReg(t)
	r.uploadFile(t, repoC)
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	time.Sleep(1500 * time.Millisecond)
	kids := r.childProcs()
	if len(kids) == 0 {
		t.Fatalf("no registry child found; log:\n%s", r.log())
	}
	if err := syscall.Kill(kids[0], syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	code := r.waitExit(t, 5*time.Second)
	if code != 137 {
		t.Fatalf("serve.sh exited %d after the registry child was killed, want 137; log:\n%s", code, r.log())
	}
	r.assertNoLeftovers(t)
}

func TestG3FutureStateFileCountsAsDue(t *testing.T) {
	t.Parallel()
	r := mkReg(t)
	writeState(t, r, 24*time.Hour)
	r.launch(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	if !r.waitLogContains(t, "cleanup: starting", 10*time.Second) {
		t.Fatalf("a state file in the future blocks the cleanup; log:\n%s", r.log())
	}
}

func TestG3NoUnrecognizedVariableWarnings(t *testing.T) {
	t.Parallel()
	r := newReg(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	time.Sleep(300 * time.Millisecond)
	for _, name := range []string{"REGISTRY_CLEANUP_HOURS", "REGISTRY_KEEP_BACKUPS", "REGISTRY_SERVE_TICK"} {
		if strings.Contains(r.log(), "Ignoring unrecognized environment variable "+name) {
			t.Fatalf("registry warns about %s; log:\n%s", name, r.log())
		}
	}
}

func TestG3PrunesOldBackupsKeepsTheRest(t *testing.T) {
	t.Parallel()
	r := mkReg(t)
	hold := r.holdUploads(t, repoA)
	r.launch(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	backups := map[string]v1.Image{tag1: nil, tag2: nil, tag3: nil, tag4: nil, tag5: nil}
	for tag := range backups {
		backups[tag] = newImage(t, time.Now().UnixNano())
		r.push(t, repoA, tag, backups[tag])
	}
	r.push(t, repoB, tag1, newImage(t, time.Now().UnixNano()))
	snap1 := newImage(t, time.Now().UnixNano())
	snap2 := newImage(t, time.Now().UnixNano())
	r.push(t, "daytona/snap", "latest", snap1)
	r.push(t, "daytona/snap", "latest", snap2)
	r.push(t, "daytona/daytona-import", "v1", newImage(t, time.Now().UnixNano()))
	oldLayer := firstLayer(t, backups[tag1])
	snap1Digest, _ := snap1.Digest()
	snap2Layer := firstLayer(t, snap2)
	hold()
	r.waitDone(t, 30*time.Second)

	tags := r.tagsOf(t, repoA)
	sort.Strings(tags)
	if len(tags) != 2 || tags[0] != tag4 || tags[1] != tag5 {
		t.Fatalf("backup tags after cleanup: %v, want [%s %s]", tags, tag4, tag5)
	}
	if got := r.tagsOf(t, repoB); len(got) != 1 || got[0] != tag1 {
		t.Fatalf("%s lost its only backup: %v", repoB, got)
	}
	r.pullWhole(t, repoA, tag4)
	r.pullWhole(t, repoA, tag5)
	r.pullWhole(t, repoB, tag1)
	r.pullWhole(t, "daytona/snap", "latest")
	r.pullWhole(t, "daytona/daytona-import", "v1")
	if s := r.httpStatus(t, "GET", "/v2/"+repoA+"/manifests/"+tag1, nil); s != 404 {
		t.Fatalf("removed backup tag should 404, got %d", s)
	}
	if s := r.httpStatus(t, "GET", "/v2/"+repoA+"/blobs/sha256:"+oldLayer, nil); s != 404 {
		t.Fatalf("data of a removed backup is still in the registry (blob %s, status %d)", oldLayer, s)
	}
	img := r.pull(t, r.addr()+"/daytona/snap@sha256:"+snap1Digest.Hex)
	if _, err := img.Digest(); err != nil {
		t.Fatalf("untagged manifest %s should still pull: %v", snap1Digest, err)
	}
	if s := r.httpStatus(t, "GET", "/v2/daytona/snap/blobs/sha256:"+snap2Layer, nil); s != 200 {
		t.Fatalf("data of the daytona/snap image is gone (status %d)", s)
	}
	r.push(t, repoA, tag6, backups[tag1])
	r.pullWhole(t, repoA, tag6)
	if _, err := os.Stat(statePath(r)); err != nil {
		t.Fatalf("no cleanup state file after a successful cleanup: %v", err)
	}
}

func TestG3ReadsWorkDuringCleanupWritesRefused(t *testing.T) {
	t.Parallel()
	shim := writeShim(t, "#!/bin/sh\nif [ \"$1\" = garbage-collect ]; then\n  sleep 2\nfi\nexec "+requireRegistryBinary(t)+" \"$@\"\n")
	env := map[string]string{}
	for k, v := range fastCleanup {
		env[k] = v
	}
	env["PATH"] = withPath(t, shim)
	r := mkReg(t)
	hold := r.holdUploads(t, repoC)
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	for i, tag := range []string{tag1, tag2, tag3} {
		r.push(t, repoC, tag, newImage(t, int64(i)))
	}
	hold()
	refused := false
	pulledDuring := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(r.log(), "cleanup: done") || strings.Contains(r.log(), "cleanup: failed") {
			break
		}
		code := r.httpStatus(t, "PUT", "/v2/"+repoC+"/manifests/probe", []byte("{}"))
		if code == 405 {
			refused = true
			if body, err := httpGetBody(r.url("/v2/" + repoC + "/manifests/" + tag2)); err == nil && len(body) > 0 {
				pulledDuring = true
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.push(t, repoC, tag6, newImage(t, 99))
	r.pullWhole(t, repoC, tag6)
	r.pullWhole(t, repoC, tag2)
	if !refused {
		t.Fatalf("no push was refused with 405 during the cleanup; log:\n%s", r.log())
	}
	if !pulledDuring {
		t.Fatalf("no pull succeeded while writes were refused; log:\n%s", r.log())
	}
	if got := len(r.tagsOf(t, repoC)); got < 2 {
		t.Fatalf("kept backups are gone; log:\n%s", r.log())
	}
}

func TestG3IncompleteKeptBackupKeepsRepoAndNextIsCleaned(t *testing.T) {
	t.Parallel()
	r := mkReg(t)
	hold := r.holdUploads(t, repoC)
	r.launch(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	newest := newImage(t, time.Now().UnixNano())
	r.push(t, repoC, tag1, newImage(t, time.Now().UnixNano()))
	r.push(t, repoC, tag2, newImage(t, time.Now().UnixNano()))
	r.push(t, repoC, tag3, newest)
	r.push(t, repoD, tag1, newImage(t, time.Now().UnixNano()))
	r.push(t, repoD, tag2, newImage(t, time.Now().UnixNano()))
	r.push(t, repoD, tag3, newImage(t, time.Now().UnixNano()))
	d := firstLayer(t, newest)
	blob := r.dataRoot + "/docker/registry/v2/blobs/sha256/" + d[:2] + "/" + d + "/data"
	if err := os.Remove(blob); err != nil {
		t.Fatal(err)
	}
	hold()
	r.waitDone(t, 30*time.Second)
	if got := len(r.tagsOf(t, repoC)); got != 3 {
		t.Fatalf("the incomplete repository lost tags (has %d, want 3); log:\n%s", got, r.log())
	}
	if got := len(r.tagsOf(t, repoD)); got != 2 {
		t.Fatalf("the next repository was not cleaned (has %d tags, want 2); log:\n%s", got, r.log())
	}
	r.pullWhole(t, repoC, tag2)
	r.pullWhole(t, repoD, tag3)
	if !strings.Contains(r.log(), "skipping") {
		t.Fatalf("no skip line for the incomplete repository; log:\n%s", r.log())
	}
}

func TestG3HangingGcRestoresRegistryWithoutState(t *testing.T) {
	t.Parallel()
	shim := writeShim(t, "#!/bin/sh\nif [ \"$1\" = garbage-collect ]; then\n  echo \"distribution/registry gc failed to complete\"\n  sleep 900\nfi\nexec "+requireRegistryBinary(t)+" \"$@\"\n")
	env := map[string]string{}
	for k, v := range fastCleanup {
		env[k] = v
	}
	env["PATH"] = withPath(t, shim)
	env["REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS"] = "2"
	env["REGISTRY_CLEANUP_RETRY_SECONDS"] = "600"
	r := mkReg(t)
	hold := r.holdUploads(t, repoC)
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	for i, tag := range []string{tag1, tag2, tag3} {
		r.push(t, repoC, tag, newImage(t, int64(i)*7))
	}
	hold()
	if !r.waitLogContains(t, "cleanup: failed", 30*time.Second) {
		t.Fatalf("cleanup with a hanging garbage-collect never failed; log:\n%s", r.log())
	}
	if !strings.Contains(r.log(), "gc failed to complete") {
		t.Fatalf("the garbage-collect's own words are missing from the log; log:\n%s", r.log())
	}
	if _, err := os.Stat(statePath(r)); err == nil {
		t.Fatalf("a failed cleanup wrote a state file; log:\n%s", r.log())
	}
	r.push(t, repoC, tag6, newImage(t, 42))
	r.pullWhole(t, repoC, tag6)
	r.pullWhole(t, repoC, tag3)
}

func TestG3KilledAtFirstRemovalFinishedAfterRestart(t *testing.T) {
	t.Parallel()
	env := map[string]string{}
	for k, v := range fastCleanup {
		env[k] = v
	}
	env["PATH"] = withPath(t, rmKillShim(t))
	r := mkReg(t)
	r.shellOverride = "sh"
	hold := r.holdUploads(t, repoC)
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	imgs := map[string]v1.Image{}
	for _, tag := range []string{tag1, tag2, tag3, tag4} {
		imgs[tag] = newImage(t, time.Now().UnixNano())
		r.push(t, repoC, tag, imgs[tag])
	}
	hold()
	if !r.waitLogContains(t, "cleanup: starting", 20*time.Second) {
		t.Fatalf("cleanup never started; log:\n%s", r.log())
	}
	r.waitExit(t, 20*time.Second)
	if _, err := os.Stat(statePath(r)); err == nil {
		t.Fatalf("a killed cleanup wrote a state file")
	}
	if err := syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Log(err)
	}
	time.Sleep(300 * time.Millisecond)
	r2 := restartReg(t, r, fastCleanup)
	r2.waitHealthy(t, 15*time.Second)
	r2.waitDone(t, 30*time.Second)
	tags := r2.tagsOf(t, repoC)
	sort.Strings(tags)
	if len(tags) != 2 || tags[0] != tag3 || tags[1] != tag4 {
		t.Fatalf("backups not pruned after the restart: %v; log:\n%s", tags, r2.log())
	}
	for _, tag := range []string{tag1, tag2} {
		d := firstLayer(t, imgs[tag])
		if s := r2.httpStatus(t, "GET", "/v2/"+repoC+"/blobs/sha256:"+d, nil); s != 404 {
			t.Fatalf("data of old backup %s survived the interrupted cleanup (status %d); log:\n%s", tag, s, r2.log())
		}
	}
	r2.pullWhole(t, repoC, tag3)
	r2.pullWhole(t, repoC, tag4)
}

func TestG3NoProjectRepositoryIsCleaned(t *testing.T) {
	t.Parallel()
	repo := "backup-77777777-2222-3333-4444-555555555555"
	r := mkReg(t)
	hold := r.holdUploads(t, repo)
	r.launch(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	for _, tag := range []string{tag1, tag2, tag3, tag4, tag5} {
		r.push(t, repo, tag, newImage(t, time.Now().UnixNano()))
	}
	hold()
	r.waitDone(t, 30*time.Second)
	tags := r.tagsOf(t, repo)
	sort.Strings(tags)
	if len(tags) != 2 || tags[0] != tag4 || tags[1] != tag5 {
		t.Fatalf("the repository directly below repositories/ was not cleaned: %v; log:\n%s", tags, r.log())
	}
	r.pullWhole(t, repo, tag5)
}

func TestG3UnwritableStateFileRunsOnce(t *testing.T) {
	t.Parallel()
	r := mkReg(t)
	if err := os.MkdirAll(statePath(r), 0o755); err != nil {
		t.Fatal(err)
	}
	r.launch(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	r.waitDone(t, 30*time.Second)
	if !strings.Contains(r.log(), "could not be written") {
		t.Fatalf("no warning about the unwritable state file; log:\n%s", r.log())
	}
	time.Sleep(4 * time.Second)
	if n := strings.Count(r.log(), "cleanup: starting"); n != 1 {
		t.Fatalf("%d cleanups ran although the state file cannot be written; log:\n%s", n, r.log())
	}
}

func TestG3KilledScriptMidCleanupDoneAgainAfterRestart(t *testing.T) {
	t.Parallel()
	shim := writeShim(t, "#!/bin/sh\nif [ \"$1\" = garbage-collect ]; then\n  sleep 900\nfi\nexec "+requireRegistryBinary(t)+" \"$@\"\n")
	env := map[string]string{}
	for k, v := range fastCleanup {
		env[k] = v
	}
	env["PATH"] = withPath(t, shim)
	env["REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS"] = "900"
	r := mkReg(t)
	hold := r.holdUploads(t, repoC)
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	imgs := map[string]v1.Image{}
	for i, tag := range []string{tag1, tag2, tag3} {
		imgs[tag] = newImage(t, int64(i)*11)
		r.push(t, repoC, tag, imgs[tag])
	}
	hold()
	if !r.waitLogContains(t, "cleanup: starting", 20*time.Second) {
		t.Fatalf("cleanup never started; log:\n%s", r.log())
	}
	if err := syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	r.cmd.Wait()
	if _, err := os.Stat(statePath(r)); err == nil {
		t.Fatalf("a killed cleanup left a state file")
	}
	time.Sleep(300 * time.Millisecond)
	restartEnv := map[string]string{}
	for k, v := range fastCleanup {
		restartEnv[k] = v
	}
	restartEnv["PATH"] = withPath(t, passThroughShim(t))
	r2 := restartReg(t, r, restartEnv)
	r2.waitHealthy(t, 15*time.Second)
	if !r2.waitLogContains(t, "cleanup: done", 60*time.Second) {
		t.Fatalf("cleanup never finished after the restart; log:\n%s", r2.log())
	}
	if got := len(r2.tagsOf(t, repoC)); got != 2 {
		t.Fatalf("backups not pruned after the restart (has %d, want 2); log:\n%s", got, r2.log())
	}
	d := firstLayer(t, imgs[tag1])
	if s := r2.httpStatus(t, "GET", "/v2/"+repoC+"/blobs/sha256:"+d, nil); s != 404 {
		t.Fatalf("data of the old backup was not reclaimed after the restart (status %d); log:\n%s", s, r2.log())
	}
	r2.push(t, repoC, tag6, newImage(t, 77))
	r2.pullWhole(t, repoC, tag2)
}

func TestG3NonUuidBackupNameLeftAlone(t *testing.T) {
	t.Parallel()
	junk := "daytona/backup-not-a-uuid"
	r := mkReg(t)
	hold := r.holdUploads(t, junk)
	r.launch(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	for _, tag := range []string{tag1, tag2, tag3} {
		r.push(t, junk, tag, newImage(t, time.Now().UnixNano()))
	}
	r.push(t, repoC, tag1, newImage(t, time.Now().UnixNano()))
	r.push(t, repoC, tag2, newImage(t, time.Now().UnixNano()))
	r.push(t, repoC, tag3, newImage(t, time.Now().UnixNano()))
	hold()
	r.waitDone(t, 30*time.Second)
	if got := len(r.tagsOf(t, junk)); got != 3 {
		t.Fatalf("%s lost tags although its name is no uuid (has %d, want 3); log:\n%s", junk, got, r.log())
	}
	if got := len(r.tagsOf(t, repoC)); got != 2 {
		t.Fatalf("the real backup repository was not cleaned (has %d tags, want 2); log:\n%s", got, r.log())
	}
	if !strings.Contains(r.log(), "skipping backup-not-a-uuid") {
		t.Fatalf("no skip line for the non-uuid repository; log:\n%s", r.log())
	}
	r.pullWhole(t, junk, tag3)
	r.pullWhole(t, repoC, tag3)
}

func TestG3TermMidCleanupEndsFast(t *testing.T) {
	t.Parallel()
	shim := writeShim(t, "#!/bin/sh\nif [ \"$1\" = garbage-collect ]; then\n  sleep 900\nfi\nexec "+requireRegistryBinary(t)+" \"$@\"\n")
	env := map[string]string{}
	for k, v := range fastCleanup {
		env[k] = v
	}
	env["PATH"] = withPath(t, shim)
	env["REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS"] = "900"
	r := mkReg(t)
	hold := r.holdUploads(t, repoC)
	r.launch(t, env)
	r.waitHealthy(t, 15*time.Second)
	r.push(t, repoC, tag1, newImage(t, 5))
	r.push(t, repoC, tag2, newImage(t, 6))
	hold()
	if !r.waitLogContains(t, "cleanup: starting", 20*time.Second) {
		t.Fatalf("cleanup never started; log:\n%s", r.log())
	}
	start := time.Now()
	r.sig(syscall.SIGTERM)
	code := r.waitExit(t, 5*time.Second)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("TERM mid-cleanup took %s, want <5s", d)
	}
	if code != 0 && code != 143 {
		t.Fatalf("serve.sh exited %d on TERM mid-cleanup, want 0 or 143 (TERM, not KILL); log:\n%s", code, r.log())
	}
	r.assertNoLeftovers(t)
}

func TestG3ScanOf500BackupsUnderTenSeconds(t *testing.T) {
	t.Parallel()
	r := mkReg(t)
	hold := r.holdUploads(t, "daytona/backup-aaaaaaaa-0000-3000-4000-000000000000")
	r.launch(t, fastCleanup)
	r.waitHealthy(t, 15*time.Second)
	srcRepo := "daytona/backup-aaaaaaaa-0000-3000-4000-000000000000"
	old := newTinyImage(t, 1)
	keepImg := newTinyImage(t, 2)
	for _, tag := range []string{tag1, tag2, tag3} {
		r.push(t, srcRepo, tag, old)
	}
	r.push(t, srcRepo, tag4, keepImg)
	r.push(t, srcRepo, tag5, keepImg)
	reposDir := r.dataRoot + "/docker/registry/v2/repositories"
	src := reposDir + "/" + srcRepo
	for i := 0; i < 99; i++ {
		clone := reposDir + "/daytona/backup-aaaaaaaa-0000-3000-4000-" + fmtPad(i)
		out, err := exec.Command("cp", "-a", src, clone).CombinedOutput()
		if err != nil {
			t.Fatalf("cloning backup repo %d: %v: %s", i, err, out)
		}
	}
	hold()
	r.waitDone(t, 60*time.Second)
	for _, l := range strings.Split(r.log(), "\n") {
		if !strings.Contains(l, "scan=") {
			continue
		}
		secs := scanSeconds(t, l)
		t.Logf("500-backup scan took %.1fs", secs)
		if secs > 10 {
			t.Fatalf("finding tags over 500 backups took %.1fs, want under 10s; line: %s", secs, l)
		}
		if !strings.Contains(l, "tags_removed=300") {
			t.Fatalf("wrong end line: %s", l)
		}
		return
	}
	t.Fatalf("no done line with scan timing; log:\n%s", r.log())
}

func fmtPad(i int) string {
	return fmt.Sprintf("%03d000000001", i)
}

func scanSeconds(t *testing.T, line string) float64 {
	t.Helper()
	i := strings.Index(line, "scan=")
	if i < 0 {
		t.Fatalf("no scan= in %s", line)
	}
	rest := line[i+len("scan="):]
	end := strings.IndexAny(rest, "s ")
	if end < 0 {
		t.Fatalf("cannot parse scan seconds from %s", line)
	}
	f, err := strconv.ParseFloat(rest[:end], 64)
	if err != nil {
		t.Fatalf("cannot parse scan seconds from %s: %v", line, err)
	}
	return f
}
