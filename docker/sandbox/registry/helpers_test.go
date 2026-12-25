package registry

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

func requireRegistryBinary(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("registry")
	if err != nil {
		t.Skipf("real registry 2.8.2 not in PATH (%v); download registry_2.8.2_linux_amd64.tar.gz from distribution/distribution releases", err)
	}
	return bin
}

func shellPrefix(t *testing.T) []string {
	t.Helper()
	if _, err := exec.LookPath("busybox"); err == nil {
		return []string{"busybox", "sh"}
	}
	return []string{"sh"}
}

func serveShPath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(wd, "serve.sh")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("serve.sh not found at %s: %v", p, err)
	}
	return p
}

var portMu sync.Mutex
var nextPort = 24000

func freePort(t *testing.T) int {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for {
		nextPort++
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(nextPort))
		if err != nil {
			continue
		}
		ln.Close()
		return nextPort
	}
}

type reg struct {
	t             *testing.T
	dir           string
	dataRoot      string
	conf          string
	logPath       string
	port          int
	cmd           *exec.Cmd
	started       time.Time
	shellOverride string
}

func mkReg(t *testing.T) *reg {
	t.Helper()
	return mkRegIn(t, "")
}

func mkRegIn(t *testing.T, parent string) *reg {
	t.Helper()
	requireRegistryBinary(t)
	var dir string
	var err error
	if parent == "" {
		dir = t.TempDir()
	} else {
		dir, err = os.MkdirTemp(parent, "regtest-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
	}
	r := &reg{
		t:        t,
		dir:      dir,
		dataRoot: filepath.Join(dir, "data"),
		conf:     filepath.Join(dir, "config.yml"),
		logPath:  filepath.Join(dir, "serve.log"),
		port:     freePort(t),
	}
	if err := os.MkdirAll(r.dataRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := fmt.Sprintf("version: 0.1\nstorage:\n  filesystem:\n    rootdirectory: %s\n  delete:\n    enabled: true\nhttp:\n  addr: 127.0.0.1:%d\n", r.dataRoot, r.port)
	if err := os.WriteFile(r.conf, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *reg) launch(t *testing.T, extraEnv map[string]string) {
	t.Helper()
	env := append(os.Environ(),
		"REGISTRY_HTTP_ADDR=127.0.0.1:"+strconv.Itoa(r.port),
		"REGISTRY_STORAGE_FILESYSTEM_ROOTDIRECTORY="+r.dataRoot,
		"REGISTRY_STORAGE_DELETE_ENABLED=true",
	)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	sh := shellPrefix(t)
	if r.shellOverride != "" {
		sh = []string{r.shellOverride}
	}
	args := append(sh, serveShPath(t), r.conf)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	cmd.Dir = t.TempDir()
	logF, err := os.OpenFile(r.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = logF
	cmd.Stderr = logF
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		logF.Close()
		t.Fatalf("starting serve.sh: %v", err)
	}
	r.cmd = cmd
	r.started = time.Now()
	t.Cleanup(func() {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			cmd.Wait()
		}
		logF.Close()
	})
}

func newReg(t *testing.T, extraEnv map[string]string) *reg {
	t.Helper()
	r := mkReg(t)
	r.launch(t, extraEnv)
	return r
}

func (r *reg) addr() string {
	return "127.0.0.1:" + strconv.Itoa(r.port)
}

func (r *reg) log() string {
	b, err := os.ReadFile(r.logPath)
	if err != nil {
		r.t.Fatalf("reading serve log: %v", err)
	}
	return string(b)
}

func (r *reg) waitHealthy(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + r.addr() + "/v2/")
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("registry at %s never answered within %s; serve.sh log:\n%s", r.addr(), timeout, r.log())
}

func (r *reg) waitExit(t *testing.T, timeout time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- r.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			r.t.Fatalf("serve.sh wait: %v", err)
		}
		return 0
	case <-time.After(timeout):
		r.t.Fatalf("serve.sh still running after %s; log:\n%s", timeout, r.log())
		return -1
	}
}

func procsMentioning(substr string) []int {
	var pids []int
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return pids
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(b) == 0 {
			continue
		}
		if strings.Contains(strings.ReplaceAll(string(b), "\x00", " "), substr) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (r *reg) childProcs() []int {
	var out []int
	for _, pid := range procsMentioning(r.conf) {
		if r.cmd.Process != nil && pid == r.cmd.Process.Pid {
			continue
		}
		out = append(out, pid)
	}
	return out
}

func (r *reg) assertNoLeftovers(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(r.childProcs()) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("processes still alive after serve.sh ended: %v; log:\n%s", r.childProcs(), r.log())
}

func (r *reg) sig(s syscall.Signal) {
	if err := syscall.Kill(r.cmd.Process.Pid, s); err != nil {
		r.t.Fatalf("signal %v to serve.sh: %v", s, err)
	}
}

func (r *reg) ref(repo, tag string) string {
	return fmt.Sprintf("%s/%s:%s", r.addr(), repo, tag)
}

func (r *reg) push(t *testing.T, repo, tag string, img v1.Image) {
	t.Helper()
	if err := crane.Push(img, r.ref(repo, tag), crane.Insecure); err != nil {
		t.Fatalf("push %s: %v", r.ref(repo, tag), err)
	}
}

func (r *reg) pull(t *testing.T, ref string) v1.Image {
	t.Helper()
	img, err := crane.Pull(ref, crane.Insecure)
	if err != nil {
		t.Fatalf("pull %s: %v", ref, err)
	}
	return img
}

func (r *reg) httpStatus(t *testing.T, method, path string, body []byte) int {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequest(method, "http://"+r.addr()+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func newImage(t *testing.T, seed int64) v1.Image {
	t.Helper()
	img, err := random.Image(32*1024, int64(2+seed%3))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func newTinyImage(t *testing.T, seed int64) v1.Image {
	t.Helper()
	img, err := random.Image(2048, 2)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func httpGetBody(url string) ([]byte, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func statePath(r *reg) string {
	return filepath.Join(r.dataRoot, ".cleanup-last")
}

func writeState(t *testing.T, r *reg, fromNow time.Duration) {
	t.Helper()
	ts := time.Now().Add(fromNow).Unix()
	if err := os.WriteFile(statePath(r), []byte(strconv.FormatInt(ts, 10)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func restartReg(t *testing.T, old *reg, extraEnv map[string]string) *reg {
	t.Helper()
	old.launch(t, extraEnv)
	return old
}

func (r *reg) waitLogContains(t *testing.T, substr string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(r.log(), substr) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func (r *reg) uploadFile(t *testing.T, repo string) string {
	t.Helper()
	dir := filepath.Join(r.dataRoot, "docker", "registry", "v2", "repositories", repo, "_uploads", "u1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "data")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (r *reg) holdUploads(t *testing.T, repo string) func() {
	t.Helper()
	up := r.uploadFile(t, repo)
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if stop.Load() {
				return
			}
			os.Chtimes(up, time.Now(), time.Now())
			time.Sleep(300 * time.Millisecond)
		}
	}()
	return func() {
		stop.Store(true)
		<-done
	}
}

func waitStateFile(r *reg, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(statePath(r)); err == nil {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func writeShimName(t *testing.T, name, body string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "regshim-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeShim(t *testing.T, body string) string {
	t.Helper()
	return writeShimName(t, "registry", body)
}

func rmKillShim(t *testing.T) string {
	t.Helper()
	real, err := exec.LookPath("rm")
	if err != nil {
		t.Fatal(err)
	}
	return writeShimName(t, "rm", "#!/bin/sh\n"+real+" \"$@\"\nkill -9 $PPID\n")
}

func passThroughShim(t *testing.T) string {
	t.Helper()
	real := requireRegistryBinary(t)
	return writeShim(t, "#!/bin/sh\nexec "+real+" \"$@\"\n")
}

func withPath(t *testing.T, extra string) string {
	t.Helper()
	return extra + string(os.PathListSeparator) + os.Getenv("PATH")
}
