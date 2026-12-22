// Command drive runs the broker and the provider images in production mode
// (docker-compose.yml beside it) through an account sandbox's life and prints
// what held and what did not. Each suite has its own environment, and the
// suites run side by side.
//
//	go run ./test/prodmode/drive -build [-suites billing,restarts,outages,creates]
//
// PRODMODE_OVERRIDE names one more compose file, for example one that mounts
// freshly built binaries over the images'. Sandboxes are sealed throughout,
// because every node runs with SEALED_ONLY=true.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	_ "modernc.org/sqlite"
)

const (
	registry   = "0x00000000000000000000000000000000000000a1"
	account    = "acc-1"
	fullWindow = 630
	diskWindow = 30

	ticket = "ticket-é-7f3a"
	sealID = "5e11111111111111111111111111111111111111111111111111111111111111"
)

type appView struct {
	Node, Signer, SPKI    string
	SignerTaken, TLSTaken bool
}

type state struct {
	Apps      map[string]appView `json:"apps"`
	Sandboxes map[string]struct {
		State  string            `json:"state"`
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
		Env    map[string]string `json:"env"`

		Public      bool  `json:"public"`
		PublicPorts []int `json:"publicPorts"`
	} `json:"sandboxes"`
	Creates []json.RawMessage `json:"creates"`
	Lookups int               `json:"lookups"`
}

type run struct {
	dir     string
	suite   string
	net     string
	port    int
	user    *ecdsa.PrivateKey
	owner   *ecdsa.PrivateKey
	signer  string
	sandbox string
	minutes int
	outage  time.Duration
	failed  int
	results []string
	answer  map[string]any
}

func (r *run) providerURL() string { return fmt.Sprintf("https://127.0.0.1:%d", r.port) }
func (r *run) brokerURL() string   { return fmt.Sprintf("https://127.0.0.1:%d", r.port+1) }
func (r *run) control() string     { return fmt.Sprintf("http://127.0.0.1:%d", r.port+2) }

func detKey(label string) *ecdsa.PrivateKey {
	h := sha256.Sum256([]byte("prodmode|" + label))
	k, err := crypto.ToECDSA(h[:])
	if err != nil {
		panic(err)
	}
	return k
}

func addr(k *ecdsa.PrivateKey) string {
	return strings.ToLower(crypto.PubkeyToAddress(k.PublicKey).Hex())
}

func (r *run) compose(args ...string) (string, error) {
	files := []string{"compose", "-p", fmt.Sprintf("prodmode-%s-%d", r.suite, r.port), "-f", filepath.Join(r.dir, "docker-compose.yml")}
	if extra := os.Getenv("PRODMODE_OVERRIDE"); extra != "" {
		files = append(files, "-f", extra)
	}
	cmd := exec.Command("docker", append(files, args...)...)
	cmd.Env = append(os.Environ(), "PRODMODE_NET="+r.net, "PRODMODE_PROVIDER_PORT="+strconv.Itoa(r.port),
		"PRODMODE_BROKER_PORT="+strconv.Itoa(r.port+1), "PRODMODE_CONTROL_PORT="+strconv.Itoa(r.port+2))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *run) logs(service string, n int) string {
	out, _ := r.compose("logs", "--no-log-prefix", "--tail", strconv.Itoa(n), service)
	return out
}

func (r *run) getState() (*state, error) {
	resp, err := http.Get(r.control() + "/state")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var s state
	return &s, json.NewDecoder(resp.Body).Decode(&s)
}

func (r *run) pinned(app string) *http.Client {
	return &http.Client{Timeout: 180 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, MinVersion: tls.VersionTLS12,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			cert, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
			s, err := r.getState()
			if err != nil {
				return err
			}
			if got := hex.EncodeToString(sum[:]); got != s.Apps[app].SPKI {
				return fmt.Errorf("%s shows TLS key %s, its attested key is %s", app, got[:12], s.Apps[app].SPKI[:12])
			}
			return nil
		}}}}
}

func fetch(c *http.Client, method, url string, hdr map[string]string, body []byte) (int, []byte, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func nonce() string {
	b := make([]byte, 16)
	rand.Read(b) //nolint:errcheck
	return hex.EncodeToString(b)
}

func (r *run) userCall(method, path string, body []byte) (int, map[string]any, error) {
	msg, _ := json.Marshal(map[string]any{
		"action": method + ":" + path, "body_sha256": appauth.BodySum(body), "expires_at": time.Now().Add(2 * time.Minute).Unix(),
		"nonce": nonce(), "payload": map[string]any{}, "provider": r.signer,
	})
	sig, err := crypto.Sign(appauth.HashMessage(msg), r.user)
	if err != nil {
		return 0, nil, err
	}
	code, raw, err := fetch(r.pinned("broker-app"), method, r.brokerURL()+path, map[string]string{
		"X-Wallet-Address": addr(r.user), "X-Signed-Message": base64.StdEncoding.EncodeToString(msg), "X-Wallet-Signature": hex.EncodeToString(sig),
	}, body)
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil && len(raw) > 0 {
		out = map[string]any{"raw": string(raw)}
	}
	return code, out, err
}

type window struct {
	Start   int64
	RunSecs int64
	Closed  bool
	Micros  int64
}

var dbFiles = []string{"acctbroker.db", "acctbroker.db-wal", "acctbroker.db-shm"}

func (r *run) copyDB() (string, error) {
	dir, err := os.MkdirTemp("", "prodmode")
	if err != nil {
		return "", err
	}
	copied := 0
	for _, f := range dbFiles {
		if _, err := r.compose("cp", "broker:/data/"+f, filepath.Join(dir, f)); err == nil {
			copied++
		}
	}
	if copied == 0 {
		os.RemoveAll(dir)
		return "", errors.New("no database in the broker's /data")
	}
	return dir, nil
}

func (r *run) windows() ([]window, error) {
	dir, err := r.copyDB()
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	db, err := sql.Open("sqlite", filepath.Join(dir, "acctbroker.db"))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT window_start, item_json, account_items FROM usage_windows WHERE sandbox_id = ? ORDER BY window_start`, r.sandbox)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []window
	for rows.Next() {
		var w window
		var item, items []byte
		if err := rows.Scan(&w.Start, &item, &items); err != nil {
			return nil, err
		}
		var it struct {
			RunSecs int64 `json:"run_secs"`
			Closed  bool  `json:"closed"`
		}
		json.Unmarshal(item, &it) //nolint:errcheck
		w.RunSecs, w.Closed = it.RunSecs, it.Closed
		var charged []map[string]any
		json.Unmarshal(items, &charged) //nolint:errcheck
		for _, c := range charged {
			for k, v := range c {
				if n, ok := v.(float64); ok && strings.EqualFold(strings.ReplaceAll(k, "_", ""), "amountmicros") {
					w.Micros += int64(n)
				}
			}
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func show(ws []window) string {
	var b strings.Builder
	for _, w := range ws {
		fmt.Fprintf(&b, " %s run=%d", time.Unix(w.Start, 0).UTC().Format("15:04"), w.RunSecs)
		if w.Closed {
			b.WriteString(" closed")
		}
		fmt.Fprintf(&b, " %dµ;", w.Micros)
	}
	return b.String()
}

func (r *run) redis(args ...string) string {
	out, _ := r.compose(append([]string{"exec", "-T", "redis", "redis-cli"}, args...)...)
	return strings.TrimSpace(out)
}

func (r *run) step(name string, f func() (string, error)) bool {
	start := time.Now()
	detail, err := f()
	verdict := "PASS"
	if err != nil {
		verdict, r.failed = "FAIL", r.failed+1
		if detail != "" {
			detail += "; "
		}
		detail += err.Error()
	}
	line := fmt.Sprintf("%s  %-8s  %-36s %4.0fs  %s", verdict, r.suite, name, time.Since(start).Seconds(), detail)
	r.results = append(r.results, line)
	fmt.Println(line)
	return err == nil
}

func until(limit time.Duration, f func() error) error {
	deadline := time.Now().Add(limit)
	for {
		err := f()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(3 * time.Second)
	}
}

func (r *run) sandboxState() string {
	s, err := r.getState()
	if err != nil {
		return err.Error()
	}
	if b, ok := s.Sandboxes[r.sandbox]; ok {
		return b.State
	}
	return "gone"
}

func (r *run) expectState(want string, limit time.Duration) error {
	return until(limit, func() error {
		if got := r.sandboxState(); got != want {
			return fmt.Errorf("Daytona has the sandbox %s, want %s", got, want)
		}
		return nil
	})
}

func lastLines(s string, n int, match ...string) string {
	var keep []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		for _, m := range match {
			if strings.Contains(l, m) {
				if len(l) > 260 {
					l = l[:260]
				}
				keep = append(keep, l)
				break
			}
		}
	}
	if len(keep) > n {
		keep = keep[len(keep)-n:]
	}
	return strings.Join(keep, " | ")
}

func (r *run) list() (string, error) {
	body, _ := json.Marshal(map[string]any{
		"app_id": "prov-app", "chain_id": 16602, "expires_at": time.Now().Add(10 * time.Minute).Unix(), "nonce": nonce(),
		"payout": "", "registry": registry, "type": "0g-sandbox-listing-v1", "url": "https://" + r.net + ".20:8443",
	})
	sig, err := crypto.Sign(appauth.HashMessage(body), r.owner)
	if err != nil {
		return "", err
	}
	code, raw, err := fetch(r.pinned("broker-app"), http.MethodPost, r.brokerURL()+"/v1/listings", map[string]string{"X-Owner-Signature": hex.EncodeToString(sig)}, body)
	if err != nil {
		return "", err
	}
	if code != 200 {
		return "", fmt.Errorf("listing answered %d %s", code, raw)
	}
	_, raw, err = fetch(r.pinned("broker-app"), http.MethodGet, r.brokerURL()+"/v1/listings", nil, nil)
	return string(raw), err
}

func (r *run) ready() bool {
	r.compose("down", "-v", "--remove-orphans") //nolint:errcheck
	if out, err := r.compose("up", "-d", "--no-build"); err != nil {
		return r.step("environment", func() (string, error) { return out, err })
	}
	ok := r.step("provider serves its attested TLS", func() (string, error) {
		return "", until(40*time.Second, func() error {
			code, _, err := fetch(r.pinned("prov-app"), http.MethodGet, r.providerURL()+"/healthz", nil, nil)
			if err == nil && code != 200 {
				err = fmt.Errorf("healthz %d", code)
			}
			return err
		})
	})
	okB := r.step("broker serves its attested TLS", func() (string, error) {
		err := until(40*time.Second, func() error {
			code, _, err := fetch(r.pinned("broker-app"), http.MethodGet, r.brokerURL()+"/healthz", nil, nil)
			if err == nil && code != 200 {
				err = fmt.Errorf("healthz %d", code)
			}
			return err
		})
		if err != nil {
			return "log: " + lastLines(r.logs("broker", 20), 2, "fatal", "error", "listening"), err
		}
		return "", nil
	})
	okS := r.step("broker signs as its app signer", func() (string, error) {
		s, err := r.getState()
		if err != nil {
			return "", err
		}
		if !s.Apps["broker-app"].SignerTaken {
			err = errors.New("the broker never took its app signer (GetAppSigner)")
		}
		if okB {
			_, raw, ferr := fetch(r.pinned("broker-app"), http.MethodGet, r.brokerURL()+"/api/info", nil, nil)
			if ferr != nil {
				return "", ferr
			}
			var info struct {
				Signer string `json:"signer"`
			}
			json.Unmarshal(raw, &info) //nolint:errcheck
			r.signer = info.Signer
			switch info.Signer {
			case s.Apps["broker-app"].Signer:
			case s.Apps["broker-app"].Node:
				err = errors.New("/api/info shows the node signer, which no other app accepts")
			default:
				err = fmt.Errorf("/api/info shows %s, the app signer is %s", info.Signer, s.Apps["broker-app"].Signer)
			}
		}
		return "", err
	})
	if !ok || !okB || !okS {
		return false
	}
	if !r.step("listing accepted", r.list) {
		return false
	}
	first := r.step("first usage report accepted", func() (string, error) {
		return "", until(170*time.Second, func() error {
			if v := r.redis("GET", "acct:report:last_ok"); v == "" {
				return errors.New("no report was accepted; provider log: " + lastLines(r.logs("provider", 200), 1, "acctusage"))
			}
			return nil
		})
	})
	r.step("no report refused on the way", func() (string, error) {
		if n := strings.Count(r.logs("provider", 1000), "report refused by the broker"); n > 0 {
			return "", fmt.Errorf("%d refused reports, each a critical alert", n)
		}
		return "", nil
	})
	if !first {
		return false
	}
	name := "create through the broker"
	if r.suite == "creates" {
		name = "a create that takes 40 s"
		http.Post(r.control()+"/create?takes=40s", "", nil) //nolint:errcheck
	}
	if !r.step(name, r.create) {
		return false
	}
	r.step("the answer has the preview address", func() (string, error) {
		urls, _ := r.answer["preview_urls"].(map[string]any)
		if want := "http://8080-" + r.sandbox + ".preview.example"; urls["8080"] != want {
			return "", fmt.Errorf("preview_urls = %v, want %s for 8080", urls, want)
		}
		return "", nil
	})
	r.step("the answer has the container's certificate", func() (string, error) {
		s, err := r.getState()
		if err != nil {
			return "", err
		}
		env, _ := r.answer["env"].(map[string]any)
		if want := s.Sandboxes[r.sandbox].Env["SANDBOX_SEAL_ATTESTATION"]; want == "" || env["SANDBOX_SEAL_ATTESTATION"] != want {
			return "", errors.New("SANDBOX_SEAL_ATTESTATION is missing: an attestor refuses to provision this container")
		}
		if len(env) != 1 {
			return "", fmt.Errorf("env in the answer has %d variables, want the certificate alone", len(env))
		}
		return "", nil
	})
	return true
}

var createBody = []byte(`{"snapshot":"agentdna-base","sealed":true,"seal_id":"` + sealID + `","name":"agent-7",` +
	`"env":{"SEAL_BOOT_TICKET":"` + ticket + `","API_KEY":"k-1"},"labels":{"team":"x"}}`)

func (r *run) create() (string, error) {
	code, out, err := r.userCall(http.MethodPost, "/api/sandbox", createBody)
	if err != nil {
		return "", err
	}
	id, _ := out["id"].(string)
	if code != 200 || id == "" {
		s, _ := r.getState()
		return "", fmt.Errorf("create answered %d %v; sandboxes at Daytona: %d; provider log: %s", code, out, len(s.Sandboxes),
			lastLines(r.logs("provider", 60), 2, "error", "warn"))
	}
	r.sandbox = id
	answer, _ := json.Marshal(out)
	if strings.Contains(string(answer), "SANDBOX_SEAL_KEY") || strings.Contains(string(answer), ticket) {
		return "", fmt.Errorf("the create answer carries a secret: %s", answer)
	}
	r.answer = out
	s, err := r.getState()
	if err != nil {
		return "", err
	}
	box := s.Sandboxes[id]
	for k, want := range map[string]string{"daytona-owner": "acct:" + account, "0g-billing": "account", "team": "x",
		"0g-sealed": "true", "0g-seal-id": sealID} {
		if box.Labels[k] != want {
			return "", fmt.Errorf("label %s at Daytona = %q, want %q", k, box.Labels[k], want)
		}
	}
	if box.Env["SEAL_BOOT_TICKET"] != ticket || box.Env["API_KEY"] != "k-1" || box.Env["SANDBOX_SEAL_KEY"] == "" ||
		box.Env["SANDBOX_SEAL_ATTESTATION"] == "" || box.Name != "agent-7" {
		return "", errors.New("the name or the env did not reach Daytona as sent")
	}
	if !box.Public || len(box.PublicPorts) != 1 || box.PublicPorts[0] != 8080 {
		return "", fmt.Errorf("ports at Daytona = %v %v, want only 8080", box.Public, box.PublicPorts)
	}
	return string(answer), nil
}

func (r *run) refusals() {
	r.step("an unsealed create is refused", func() (string, error) {
		before, err := r.getState()
		if err != nil {
			return "", err
		}
		code, out, err := r.userCall(http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"agentdna-base"}`))
		if err != nil {
			return "", err
		}
		after, err := r.getState()
		if err != nil {
			return "", err
		}
		if code < 400 || code >= 500 || len(after.Sandboxes) != len(before.Sandboxes) {
			err = fmt.Errorf("answered %d; Daytona went from %d to %d sandboxes", code, len(before.Sandboxes), len(after.Sandboxes))
		}
		return fmt.Sprintf("%d %v", code, out), err
	})
	r.step("the user's env is off the broker's disk", func() (string, error) {
		var hits []string
		err := until(75*time.Second, func() error {
			hits = hits[:0]
			dir, err := r.copyDB()
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			for _, f := range dbFiles {
				if raw, err := os.ReadFile(filepath.Join(dir, f)); err == nil && bytes.Contains(raw, []byte(ticket)) {
					hits = append(hits, f)
				}
			}
			if len(hits) > 0 {
				return fmt.Errorf("the boot ticket is still in %v", hits)
			}
			return nil
		})
		return "", err
	})
}

func (r *run) billing() {
	r.refusals()
	r.step(fmt.Sprintf("%d full minutes billed exactly", r.minutes), func() (string, error) {
		var ws []window
		err := until(time.Duration(r.minutes+4)*time.Minute, func() error {
			var err error
			if ws, err = r.windows(); err != nil {
				return err
			}
			full := 0
			for _, w := range ws {
				if w.RunSecs == 60 {
					full++
					if w.Micros != fullWindow {
						return fmt.Errorf("a full window billed %d micro-USD, want %d", w.Micros, fullWindow)
					}
				}
			}
			if full < r.minutes {
				return fmt.Errorf("%d full windows so far", full)
			}
			return nil
		})
		if err == nil {
			for i := 1; i < len(ws); i++ {
				if ws[i].Start != ws[i-1].Start+60 || (i < len(ws)-1 && ws[i].RunSecs != 60) {
					err = errors.New("a window between the first and the last is missing or short")
				}
			}
		}
		return show(ws), err
	})
	r.step("stop, then disk only", func() (string, error) {
		code, out, err := r.userCall(http.MethodPost, "/api/sandbox/"+r.sandbox+"/stop", []byte("{}"))
		if err != nil || code != 200 {
			return "", fmt.Errorf("stop answered %d %v %v", code, out, err)
		}
		if err := r.expectState("stopped", 20*time.Second); err != nil {
			return "", err
		}
		var ws []window
		err = until(4*time.Minute, func() error {
			var err error
			if ws, err = r.windows(); err != nil {
				return err
			}
			if last := ws[len(ws)-1]; last.RunSecs != 0 || last.Micros != diskWindow {
				return fmt.Errorf("last window run=%d %d micro-USD, want 0 and %d", last.RunSecs, last.Micros, diskWindow)
			}
			return nil
		})
		return show(ws), err
	})
	r.step("start again", func() (string, error) { return "", r.startSandbox() })
	r.step("delete closes the bill", func() (string, error) {
		code, out, err := r.userCall(http.MethodDelete, "/api/sandbox/"+r.sandbox, nil)
		if err != nil || code >= 300 {
			return "", fmt.Errorf("delete answered %d %v %v", code, out, err)
		}
		if err := r.expectState("gone", 90*time.Second); err != nil {
			return "", err
		}
		var ws []window
		err = until(4*time.Minute, func() error {
			var err error
			if ws, err = r.windows(); err != nil {
				return err
			}
			if !ws[len(ws)-1].Closed {
				return errors.New("no closed window yet")
			}
			return nil
		})
		if err != nil {
			return show(ws), err
		}
		n := len(ws)
		time.Sleep(130 * time.Second)
		if ws, err = r.windows(); err == nil && len(ws) != n {
			err = fmt.Errorf("%d windows arrived after the closed one", len(ws)-n)
		}
		return show(ws), err
	})
}

func (r *run) startSandbox() error {
	code, out, err := r.userCall(http.MethodPost, "/api/sandbox/"+r.sandbox+"/start", []byte("{}"))
	if err != nil || code != 200 {
		return fmt.Errorf("start answered %d %v %v", code, out, err)
	}
	return r.expectState("started", 20*time.Second)
}

func (r *run) restarts() {
	r.step("broker restart loses nothing", func() (string, error) {
		if out, err := r.compose("restart", "broker"); err != nil {
			return out, err
		}
		if err := until(40*time.Second, func() error {
			_, raw, err := fetch(r.pinned("broker-app"), http.MethodGet, r.brokerURL()+"/api/info", nil, nil)
			if err == nil && !strings.Contains(string(raw), r.signer) {
				return fmt.Errorf("signer changed: %s", raw)
			}
			return err
		}); err != nil {
			return "", err
		}
		mark := time.Now().Unix()
		var ws []window
		err := until(4*time.Minute, func() error {
			var err error
			if ws, err = r.windows(); err != nil {
				return err
			}
			if len(ws) == 0 || ws[len(ws)-1].Start < mark {
				return errors.New("no window that began after the restart yet")
			}
			for i := 1; i < len(ws); i++ {
				if ws[i].Start != ws[i-1].Start+60 {
					return errors.New("a window is missing")
				}
			}
			return nil
		})
		return show(ws), err
	})
	r.step("provider restart, then start", func() (string, error) {
		if out, err := r.compose("restart", "-t", "40", "provider"); err != nil {
			return out, err
		}
		if err := until(40*time.Second, func() error {
			_, _, err := fetch(r.pinned("prov-app"), http.MethodGet, r.providerURL()+"/healthz", nil, nil)
			return err
		}); err != nil {
			return "", err
		}
		after := r.sandboxState()
		began := time.Now()
		err := until(3*time.Minute, r.startSandbox)
		return fmt.Sprintf("the restart left it %s; it took a start after %s", after, time.Since(began).Round(time.Second)), err
	})
	r.step("billing continues", func() (string, error) {
		mark := time.Now().Unix()
		var ws []window
		err := until(4*time.Minute, func() error {
			var err error
			if ws, err = r.windows(); err != nil {
				return err
			}
			if last := ws[len(ws)-1]; last.Start < mark || last.RunSecs != 60 {
				return errors.New("no full window since the restart yet")
			}
			return nil
		})
		return show(ws), err
	})
}

func (r *run) outages() {
	r.step(fmt.Sprintf("identity lookup down for %s", r.outage), func() (string, error) {
		http.Post(r.control()+"/scan?down=1", "", nil)       //nolint:errcheck
		defer http.Post(r.control()+"/scan?down=0", "", nil) //nolint:errcheck
		began := time.Now()
		for time.Since(began) < r.outage {
			if got := r.sandboxState(); got != "started" {
				return "provider log: " + lastLines(r.logs("provider", 200), 1, "acctusage"),
					fmt.Errorf("the running sandbox was %s %s into the outage", got, time.Since(began).Round(time.Second))
			}
			time.Sleep(5 * time.Second)
		}
		return "still running", nil
	})
	r.step("works again after the outage", func() (string, error) {
		return "", until(3*time.Minute, func() error {
			if r.sandboxState() != "started" {
				return r.startSandbox()
			}
			return nil
		})
	})
}

func (r *run) creates() {
	r.step("one create, one sandbox", func() (string, error) {
		time.Sleep(20 * time.Second)
		s, err := r.getState()
		if err == nil && (len(s.Creates) != 1 || len(s.Sandboxes) != 1) {
			err = fmt.Errorf("%d creates and %d sandboxes at Daytona", len(s.Creates), len(s.Sandboxes))
		}
		return "", err
	})
	http.Post(r.control()+"/create?takes=0s&dies=1", "", nil) //nolint:errcheck
	r.step("a container that dies at its start is an error", func() (string, error) {
		code, out, err := r.userCall(http.MethodPost, "/api/sandbox", createBody)
		if err == nil && (code < 400 || code >= 500) {
			err = fmt.Errorf("answered %d %v", code, out)
		}
		return fmt.Sprint(code, " ", out), err
	})
	r.step("and its sandbox does not stay behind", func() (string, error) {
		var left []string
		err := until(4*time.Minute, func() error {
			s, err := r.getState()
			if err != nil {
				return err
			}
			left = nil
			for id, b := range s.Sandboxes {
				if id != r.sandbox {
					left = append(left, id+" "+b.State)
				}
			}
			if len(left) > 0 {
				return fmt.Errorf("still at Daytona: %v", left)
			}
			return nil
		})
		return "", err
	})
}

func (r *run) noSecretInLogs() {
	r.step("no value of the user's env in a log", func() (string, error) {
		var hits []string
		for _, svc := range []string{"broker", "provider"} {
			if l := r.logs(svc, 100000); strings.Contains(l, ticket) || strings.Contains(l, "SANDBOX_SEAL_KEY") {
				hits = append(hits, svc)
			}
		}
		if len(hits) > 0 {
			return "", fmt.Errorf("env in the log of %v", hits)
		}
		return "", nil
	})
}

func main() {
	build := flag.Bool("build", false, "build the images first")
	only := flag.String("suites", "billing,restarts,outages,creates", "suites to run, each in its own environment, side by side")
	minutes := flag.Int("minutes", 3, "full minutes to bill before checking")
	outage := flag.Duration("outage", 5*time.Minute, "how long the identity lookup stays down")
	keep := flag.Bool("keep", false, "leave the environments running")
	at := flag.Int("at", 0, "first network index, to run beside another drive")
	flag.Parse()
	dir := "test/prodmode"
	user := detKey("user")
	fake, _ := json.MarshalIndent(map[string]any{
		"keys":     map[string]any{addr(user): map[string]any{"account_id": account, "principal_id": "pr-1", "products": []string{"sandbox"}}},
		"balances": map[string]any{account: 1000000000},
	}, "", " ")
	if err := os.WriteFile(filepath.Join(dir, "account.json"), append(fake, '\n'), 0o644); err != nil {
		panic(err)
	}
	all := map[string]func(*run){"billing": (*run).billing, "restarts": (*run).restarts, "outages": (*run).outages, "creates": (*run).creates}
	var runs []*run
	for i, name := range strings.Split(*only, ",") {
		if all[name] == nil {
			fmt.Println("no such suite:", name)
			os.Exit(2)
		}
		runs = append(runs, &run{dir: dir, suite: name, net: fmt.Sprintf("45.90.%d", 11+*at+i), port: 18420 + 10*(*at+i),
			user: user, owner: detKey("owner"), minutes: *minutes, outage: *outage})
	}
	if *build {
		if out, err := runs[0].compose("build"); err != nil {
			fmt.Println(out)
			os.Exit(2)
		}
	}
	var wg sync.WaitGroup
	for _, r := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r.ready() {
				all[r.suite](r)
				r.noSecretInLogs()
			}
			if !*keep {
				r.compose("down", "-v") //nolint:errcheck
			}
		}()
	}
	wg.Wait()
	steps, failed := 0, 0
	for _, r := range runs {
		steps, failed = steps+len(r.results), failed+r.failed
	}
	fmt.Printf("%d steps, %d failed\n", steps, failed)
	if failed > 0 {
		os.Exit(1)
	}
}
