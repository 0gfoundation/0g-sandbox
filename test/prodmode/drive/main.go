// Command drive runs the broker and the provider images in production mode
// (docker-compose.yml beside it) through an account sandbox's life and prints
// what held and what did not. Each suite has its own environment, and the
// suites run side by side.
//
//	go run ./test/prodmode/drive -build [-suites billing,grants]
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
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/0gfoundation/0g-sandbox/test/prodmode/code"
	"github.com/ethereum/go-ethereum/crypto"
	_ "modernc.org/sqlite"
)

const (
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
	Creates   []json.RawMessage `json:"creates"`
	Lookups   int               `json:"lookups"`
	ScanReads int               `json:"scan_reads"`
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
	list    string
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
		"PRODMODE_BROKER_PORT="+strconv.Itoa(r.port+1), "PRODMODE_CONTROL_PORT="+strconv.Itoa(r.port+2), "PRODMODE_CODE_FILE="+r.list)
	if r.suite == "entry" {
		cmd.Env = append(cmd.Env, "LEASE_SECS=300")
	}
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
	return r.callAs(r.user, method, path, body)
}

func (r *run) callAs(key *ecdsa.PrivateKey, method, path string, body []byte) (int, map[string]any, error) {
	return r.callAbout(key, method, path, "", map[string]any{}, body)
}

func (r *run) callAbout(key *ecdsa.PrivateKey, method, path, resource string, payload any, body []byte) (int, map[string]any, error) {
	code, raw, err := r.callRaw(key, method, path, resource, payload, body)
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil && len(raw) > 0 {
		out = map[string]any{"raw": string(raw)}
	}
	return code, out, err
}

func (r *run) callRaw(key *ecdsa.PrivateKey, method, path, resource string, payload any, body []byte) (int, []byte, error) {
	msg, _ := json.Marshal(map[string]any{
		"action": method + ":" + path, "body_sha256": appauth.BodySum(body), "expires_at": time.Now().Add(2 * time.Minute).Unix(),
		"nonce": nonce(), "payload": payload, "provider": r.signer, "resource_id": resource,
	})
	sig, err := crypto.Sign(appauth.HashMessage(msg), key)
	if err != nil {
		return 0, nil, err
	}
	return fetch(r.pinned("broker-app"), method, r.brokerURL()+path, map[string]string{
		"X-Wallet-Address": addr(key), "X-Signed-Message": base64.StdEncoding.EncodeToString(msg), "X-Wallet-Signature": hex.EncodeToString(sig),
	}, body)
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

type snapshot struct {
	Name         string `json:"name"`
	ImageHash    string `json:"image_hash"`
	HourlyMicros int64  `json:"hourly_micros"`
}

type provider struct {
	AppID       string     `json:"app_id"`
	URL         string     `json:"url"`
	State       string     `json:"state"`
	Note        string     `json:"note"`
	Owner       string     `json:"owner"`
	Region      string     `json:"region"`
	Code        string     `json:"code"`
	CodeNote    string     `json:"code_note"`
	SealedOnly  bool       `json:"sealed_only"`
	OtherApps   []string   `json:"other_apps"`
	Snapshots   []snapshot `json:"snapshots"`
	OpenOrders  int        `json:"open_orders"`
	RunningCode []struct {
		Node        string `json:"node"`
		Release     string `json:"release"`
		ComposeHash string `json:"compose_hash"`
	} `json:"running_code"`
	Decisions []struct {
		By     string `json:"by"`
		Action string `json:"action"`
		Reason string `json:"reason"`
	} `json:"decisions"`
}

func (p provider) String() string {
	return fmt.Sprintf("%s (%s) code %q (%s) others %v", p.State, p.Note, p.Code, p.CodeNote, p.OtherApps)
}

func (r *run) atBroker() (provider, error) {
	code, out, err := r.callAs(r.owner, http.MethodGet, "/v1/admin/providers", nil)
	if err != nil {
		return provider{}, err
	}
	if code != 200 {
		return provider{}, fmt.Errorf("the admin's list answered %d %v", code, out)
	}
	raw, _ := json.Marshal(out)
	var list struct {
		Providers []provider `json:"providers"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return provider{}, err
	}
	if len(list.Providers) != 1 || list.Providers[0].AppID != "prov-app" {
		return provider{}, fmt.Errorf("the broker knows %d providers", len(list.Providers))
	}
	return list.Providers[0], nil
}

func (r *run) becomes(state string, limit time.Duration) (provider, error) {
	var p provider
	err := until(limit, func() error {
		var err error
		if p, err = r.atBroker(); err != nil {
			return err
		}
		if p.State != state {
			return fmt.Errorf("the provider is %s, want %s", p, state)
		}
		return nil
	})
	return p, err
}

// waits is the provider once it waits for the admin and the broker has read its code: it is listed a moment earlier.
func (r *run) waits(limit time.Duration) (provider, error) {
	p, err := r.becomes("pending", limit)
	if err != nil {
		return p, err
	}
	err = until(30*time.Second, func() error {
		var err error
		if p, err = r.atBroker(); err == nil && p.Code == "" {
			err = fmt.Errorf("the provider is %s, its code not read yet", p)
		}
		return err
	})
	return p, err
}

func (r *run) decide(key *ecdsa.PrivateKey, action string, body map[string]any) (int, map[string]any, error) {
	raw, _ := json.Marshal(body)
	return r.callAs(key, http.MethodPost, "/v1/admin/providers/prov-app/"+action, raw)
}

func (r *run) admit(owner string) error {
	code, out, err := r.decide(r.owner, "admit", map[string]any{"owner": owner})
	if err != nil {
		return err
	}
	if code != 200 || out["state"] != "listed" {
		return fmt.Errorf("admit answered %d %v", code, out)
	}
	return nil
}

func (r *run) offers() ([]provider, error) {
	code, raw, err := fetch(r.pinned("broker-app"), http.MethodGet, r.brokerURL()+"/v1/listings", nil, nil)
	if err != nil || code != 200 {
		return nil, fmt.Errorf("the price list answered %d %v", code, err)
	}
	var out struct {
		Listings []provider `json:"listings"`
	}
	return out.Listings, json.Unmarshal(raw, &out)
}

func (r *run) nobodyOrders() error {
	offers, err := r.offers()
	if err != nil {
		return err
	}
	for _, p := range offers {
		if p.State == "listed" {
			return fmt.Errorf("the price list still offers %s", p.AppID)
		}
	}
	code, out, err := r.userCall(http.MethodPost, "/api/sandbox", createBody)
	if err != nil {
		return err
	}
	if code != 409 || out["error"] != "no_provider" {
		return fmt.Errorf("a create answered %d %v, want 409 no_provider", code, out)
	}
	return nil
}

func (r *run) approve(releases ...string) error {
	list := appcode.List{Releases: []appcode.Release{}}
	for _, name := range releases {
		rel := code.Release(name)
		rel.Retired = name == "release 0"
		list.Releases = append(list.Releases, rel)
	}
	raw, err := json.MarshalIndent(list, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(r.list, raw, 0o644)
}

func (r *run) tell(path string) error {
	resp, err := http.Post(r.control()+path, "", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("control %s: %d", path, resp.StatusCode)
	}
	return nil
}

func (r *run) join() bool {
	var p provider
	if !r.step("the provider checks in and waits", func() (string, error) {
		var err error
		if p, err = r.waits(150 * time.Second); err != nil {
			return "provider log: " + lastLines(r.logs("provider", 200), 2, "check", "acctusage"), err
		}
		if p.Code != "release 1" || p.Region != "eu-west" || p.Owner != addr(r.owner) || p.URL != "https://"+r.net+".20:8443" || !p.SealedOnly {
			return "", fmt.Errorf("the broker read %+v", p)
		}
		if fmt.Sprint(p.OtherApps) != "[tapp-monitor]" {
			return "", fmt.Errorf("other apps on the machine: %v, want tapp-monitor", p.OtherApps)
		}
		return p.String(), nil
	}) {
		return false
	}
	r.step("nobody can order there yet", func() (string, error) { return "", r.nobodyOrders() })
	ok := r.step("only the admin lets it in", func() (string, error) {
		for _, try := range []struct {
			who   *ecdsa.PrivateKey
			owner string
			want  int
			text  string
		}{{r.user, addr(r.owner), 403, "not_admin"}, {r.owner, addr(r.user), 409, "owner_changed"}} {
			code, out, err := r.decide(try.who, "admit", map[string]any{"owner": try.owner})
			if err != nil || code != try.want || out["error"] != try.text {
				return "", fmt.Errorf("answered %d %v %v, want %d %s", code, out, err, try.want, try.text)
			}
		}
		if code, out, err := r.callAs(r.user, http.MethodGet, "/v1/admin/providers", nil); err != nil || code != 403 {
			return "", fmt.Errorf("a user reads the admin's list: %d %v %v", code, out, err)
		}
		if err := r.admit(p.Owner); err != nil {
			return "", err
		}
		if err := r.admit(p.Owner); err != nil {
			return "", err
		}
		after, err := r.atBroker()
		if err == nil && (len(after.Decisions) != 1 || after.Decisions[0].By != addr(r.owner)) {
			err = fmt.Errorf("decisions %+v, want one", after.Decisions)
		}
		return after.String(), err
	})
	r.step("it is in the price list", func() (string, error) {
		offers, err := r.offers()
		if err != nil {
			return "", err
		}
		if len(offers) != 1 || offers[0].State != "listed" || len(offers[0].Snapshots) == 0 || offers[0].Code != "release 1" || offers[0].Region != "eu-west" {
			return "", fmt.Errorf("%+v", offers)
		}
		if !strings.HasPrefix(offers[0].Snapshots[0].ImageHash, "sha256:") {
			return "", fmt.Errorf("no image hash: %+v", offers[0].Snapshots)
		}
		return fmt.Sprintf("%+v", offers[0].Snapshots), nil
	})
	return ok
}

func (r *run) ready() bool {
	if !r.step("the approved code is written", func() (string, error) { return "", r.approve("release 1", "release 2", "release 0") }) {
		return false
	}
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
	if !r.join() {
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
		var certificate struct {
			ImageHash string `json:"image_hash"`
		}
		text, _ := env["SANDBOX_SEAL_ATTESTATION"].(string)
		offers, err := r.offers()
		if err != nil || json.Unmarshal([]byte(text), &certificate) != nil || len(offers) != 1 || certificate.ImageHash == "" || certificate.ImageHash != offers[0].Snapshots[0].ImageHash {
			return "", fmt.Errorf("the certificate names %q, the price list %+v %v", certificate.ImageHash, offers, err)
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

func (r *run) runsOn(span time.Duration) error {
	began := time.Now()
	for time.Since(began) < span {
		if got := r.sandboxState(); got != "started" {
			return fmt.Errorf("the running sandbox was %s after %s; provider: %s", got, time.Since(began).Round(time.Second),
				lastLines(r.logs("provider", 200), 1, "acctusage"))
		}
		time.Sleep(5 * time.Second)
	}
	return nil
}

func (r *run) everyMinuteBilled(from, to int64) (string, error) {
	first, last := (from/60+1)*60, to/60*60-60
	var ws []window
	err := until(3*time.Minute, func() error {
		all, err := r.windows()
		if err != nil {
			return err
		}
		ws = nil
		charged := map[int64]window{}
		for _, w := range all {
			if w.Start >= first && w.Start <= last {
				ws = append(ws, w)
				charged[w.Start] = w
			}
		}
		for at := first; at <= last; at += 60 {
			if w := charged[at]; w.RunSecs != 60 || w.Micros == 0 {
				return fmt.Errorf("the minute from %s was billed with %d s and %dµ", time.Unix(at, 0).UTC().Format("15:04"), w.RunSecs, w.Micros)
			}
		}
		return nil
	})
	return show(ws), err
}

func (r *run) outages() {
	defer r.tell("/scan?down=0") //nolint:errcheck
	began := time.Now()
	r.step(fmt.Sprintf("runs on for %s without the scan", r.outage/2), func() (string, error) {
		if err := r.tell("/scan?down=1"); err != nil {
			return "", err
		}
		return "", r.runsOn(r.outage / 2)
	})
	r.step("a broker that starts now knows it too", func() (string, error) {
		if err := r.restart("broker"); err != nil {
			return "", err
		}
		return "", r.runsOn(r.outage - r.outage/2)
	})
	r.step("every minute of it is billed", func() (string, error) { return r.everyMinuteBilled(began.Unix(), time.Now().Unix()) })
	r.step("nobody orders there meanwhile", func() (string, error) {
		before, err := r.getState()
		if err != nil {
			return "", err
		}
		code, out, err := r.userCall(http.MethodPost, "/api/sandbox", createBody)
		if err != nil {
			return "", err
		}
		after, err := r.getState()
		if err != nil {
			return "", err
		}
		if code != 503 && code != 409 || len(after.Creates) != len(before.Creates) {
			return "", fmt.Errorf("a create answered %d %v and reached Daytona %d times", code, out, len(after.Creates)-len(before.Creates))
		}
		return fmt.Sprintf("%d %v", code, out["error"]), nil
	})
	r.step("it can be looked at and stopped, not started", func() (string, error) {
		if code, out, err := r.userCall(http.MethodGet, "/api/sandbox/"+r.sandbox, nil); err != nil || code != 200 || out["state"] != "started" {
			return "", fmt.Errorf("a look answered %d %v %v", code, out, err)
		}
		if code, out, err := r.sandboxCall("stop"); err != nil || code != 200 {
			return "", fmt.Errorf("stop answered %d %v %v", code, out, err)
		}
		if err := r.expectState("stopped", 20*time.Second); err != nil {
			return "", err
		}
		code, out, err := r.sandboxCall("start")
		if err != nil || code != 503 || out["error"] != "identity_unavailable" {
			return "", fmt.Errorf("start answered %d %v %v, want 503 identity_unavailable", code, out, err)
		}
		return "", r.expectState("stopped", 0)
	})
	r.step("works again after the outage", func() (string, error) {
		if err := r.tell("/scan?down=0"); err != nil {
			return "", err
		}
		back := time.Now()
		if err := until(3*time.Minute, r.startSandbox); err != nil {
			return "", err
		}
		took := time.Since(back).Round(time.Second)
		return fmt.Sprintf("started after %s", took), r.billedSince(time.Now().Unix())
	})
	r.step("nobody was turned away on the way", func() (string, error) {
		if n := strings.Count(r.logs("provider", 5000), "report refused by the broker"); n > 0 {
			return "", fmt.Errorf("%d refused reports, each a critical alert", n)
		}
		return "", nil
	})
}

func (r *run) restart(service string) error {
	if out, err := r.compose("restart", "-t", "20", service); err != nil {
		return fmt.Errorf("%s %w", out, err)
	}
	app, url := "prov-app", r.providerURL()
	if service == "broker" {
		app, url = "broker-app", r.brokerURL()
	}
	return until(40*time.Second, func() error {
		code, _, err := fetch(r.pinned(app), http.MethodGet, url+"/healthz", nil, nil)
		if err == nil && code != 200 {
			err = fmt.Errorf("healthz %d", code)
		}
		return err
	})
}

// runs restarts the provider after the machine is said to have started this. The
// broker checks one address at most once in 20 s.
func (r *run) runs(started string) error {
	time.Sleep(21 * time.Second)
	return errors.Join(r.tell(started), r.restart("provider"))
}

func (r *run) billedSince(mark int64) error {
	return until(4*time.Minute, func() error {
		ws, err := r.windows()
		if err != nil {
			return err
		}
		if len(ws) == 0 || ws[len(ws)-1].Start < mark || ws[len(ws)-1].Micros == 0 {
			return errors.New("no charge that began after it yet")
		}
		return nil
	})
}

func (r *run) sandboxCall(action string) (int, map[string]any, error) {
	return r.userCall(http.MethodPost, "/api/sandbox/"+r.sandbox+"/"+action, []byte("{}"))
}

func (r *run) entry() {
	r.step("other code on the machine pauses it", func() (string, error) {
		if err := r.runs("/code?op=start_app&app=prov-app&code=homemade&result=success"); err != nil {
			return "", err
		}
		p, err := r.becomes("suspended", 2*time.Minute)
		if err != nil {
			return "", err
		}
		if p.Note != "code not approved" || p.CodeNote == "" || len(p.RunningCode) != 1 || p.RunningCode[0].ComposeHash != code.Release("homemade").ComposeHash || p.RunningCode[0].Release != "" {
			return "", fmt.Errorf("the admin sees %+v", p)
		}
		return p.String(), nil
	})
	r.step("no order and no start there, but a stop", func() (string, error) {
		if err := r.nobodyOrders(); err != nil {
			return "", err
		}
		if code, out, err := r.sandboxCall("stop"); err != nil || code != 200 {
			return "", fmt.Errorf("stop answered %d %v %v", code, out, err)
		}
		if err := r.expectState("stopped", 20*time.Second); err != nil {
			return "", err
		}
		code, out, err := r.sandboxCall("start")
		if err != nil || code != 403 || out["error"] != "provider_code_not_approved" {
			return "", fmt.Errorf("start answered %d %v %v", code, out, err)
		}
		return "", r.expectState("stopped", 0)
	})
	r.step("its usage is billed all the same", func() (string, error) { return "", r.billedSince(time.Now().Unix()) })
	r.step("a reboot with an approved release brings it back", func() (string, error) {
		if err := r.runs("/code?reboot=1&code=release+2"); err != nil {
			return "", err
		}
		p, err := r.becomes("listed", 3*time.Minute)
		if err == nil && p.Code != "release 2" {
			err = fmt.Errorf("code %q", p.Code)
		}
		if err != nil {
			return "", err
		}
		return p.String(), until(time.Minute, r.startSandbox)
	})
	r.step("a retired release is not enough", func() (string, error) {
		if err := r.runs("/code?reboot=1&code=release+0"); err != nil {
			return "", err
		}
		p, err := r.becomes("suspended", 2*time.Minute)
		if err != nil {
			return "", err
		}
		if err := r.runs("/code?op=start_app&app=prov-app&code=release+1&result=success"); err != nil {
			return "", err
		}
		_, err = r.becomes("listed", 3*time.Minute)
		return p.String() + ", then upgraded from it", err
	})
	r.step("a new app on the machine is shown, nothing else", func() (string, error) {
		if err := r.runs("/code?op=start_app&app=stranger&code=x&result=success"); err != nil {
			return "", err
		}
		var p provider
		err := until(2*time.Minute, func() error {
			var err error
			if p, err = r.atBroker(); err == nil && (fmt.Sprint(p.OtherApps) != "[stranger tapp-monitor]" || p.State != "listed") {
				err = fmt.Errorf("%s", p)
			}
			return err
		})
		return p.String(), err
	})
	r.step("three minutes without the scan change nothing", func() (string, error) {
		if err := r.tell("/scan?down=1"); err != nil {
			return "", err
		}
		defer r.tell("/scan?down=0") //nolint:errcheck
		began := time.Now()
		for time.Since(began) < 3*time.Minute {
			if p, err := r.atBroker(); err != nil || p.State != "listed" {
				return "", fmt.Errorf("%s into the outage: %s %v", time.Since(began).Round(time.Second), p, err)
			}
			time.Sleep(10 * time.Second)
		}
		code, out, err := r.sandboxCall("stop")
		if err != nil || code != 200 {
			return "", fmt.Errorf("stop answered %d %v %v", code, out, err)
		}
		return "", r.startSandbox()
	})
	r.step("another owner waits again", func() (string, error) {
		if err := errors.Join(r.tell("/owner?app=prov-app&is=buyer"), r.restart("broker")); err != nil {
			return "", err
		}
		p, err := r.becomes("pending", 2*time.Minute)
		if err != nil {
			return "", err
		}
		if err := r.nobodyOrders(); err != nil {
			return "", err
		}
		if code, out, err := r.decide(r.owner, "admit", map[string]any{"owner": addr(r.owner)}); err != nil || code != 409 {
			return "", fmt.Errorf("admitted for the old owner: %d %v %v", code, out, err)
		}
		return p.String(), r.admit(addr(detKey("buyer")))
	})
	r.step("stopped by the admin", func() (string, error) {
		code, out, err := r.decide(r.owner, "stop", map[string]any{"reason": "asked to leave"})
		if err != nil || code != 200 || out["state"] != "stopped" {
			return "", fmt.Errorf("stop answered %d %v %v", code, out, err)
		}
		if err := r.nobodyOrders(); err != nil {
			return "", err
		}
		if err := r.billedSince(time.Now().Unix()); err != nil {
			return "", err
		}
		if got := r.sandboxState(); got != "started" {
			return "", fmt.Errorf("the running sandbox is %s", got)
		}
		if err := r.restart("provider"); err != nil {
			return "", err
		}
		return "the provider reads why, and the sandbox went on", until(2*time.Minute, func() error {
			_, raw, err := fetch(r.pinned("prov-app"), http.MethodGet, r.providerURL()+"/api/info", nil, nil)
			if err == nil && !(strings.Contains(string(raw), `"stopped"`) && strings.Contains(string(raw), "asked to leave")) {
				err = fmt.Errorf("/api/info says %s", raw)
			}
			return err
		})
	})
	r.step("and let in again", func() (string, error) { return "", r.admit(addr(detKey("buyer"))) })
	r.step("a list without its release closes it from the first moment", func() (string, error) {
		if err := errors.Join(r.approve("release 2"), r.restart("broker")); err != nil {
			return "", err
		}
		if err := r.nobodyOrders(); err != nil {
			return "", err
		}
		p, err := r.becomes("suspended", 0)
		if err != nil {
			return "", err
		}
		if err := errors.Join(r.approve("release 1", "release 2", "release 0"), r.restart("broker")); err != nil {
			return "", err
		}
		_, err = r.becomes("listed", 90*time.Second)
		return p.String() + ", back with the old list", err
	})
	r.step("a check-in nobody can have signed changes nothing", func() (string, error) {
		body := []byte(`{"url":"https://evil.example"}`)
		for _, app := range []string{"prov-app", "nobody"} {
			hdr, err := appauth.Sign(detKey("evil"), app, "broker-app", http.MethodPost, "/v1/checkin", body, json.RawMessage("{}"), time.Now())
			if err != nil {
				return "", err
			}
			began := time.Now()
			code, raw, err := fetch(r.pinned("broker-app"), http.MethodPost, r.brokerURL()+"/v1/checkin", hdr, body)
			if err != nil || code != 401 || time.Since(began) > 15*time.Second {
				return "", fmt.Errorf("as %s: %d %s %v after %s", app, code, raw, err, time.Since(began).Round(time.Second))
			}
		}
		p, err := r.atBroker()
		if err == nil && p.URL != "https://"+r.net+".20:8443" {
			err = fmt.Errorf("the url is %s now", p.URL)
		}
		return "", err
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

func (r *run) wishes() {
	var offer provider
	r.step("the price list names each snapshot's image", func() (string, error) {
		offers, err := r.offers()
		if err != nil {
			return "", err
		}
		if len(offers) != 1 || len(offers[0].Snapshots) == 0 || !strings.HasPrefix(offers[0].Snapshots[0].ImageHash, "sha256:") {
			return "", fmt.Errorf("offers: %+v", offers)
		}
		offer = offers[0]
		return offer.Snapshots[0].Name + " " + offer.Snapshots[0].ImageHash, nil
	})
	if len(offer.Snapshots) == 0 {
		return
	}
	image := offer.Snapshots[0].ImageHash
	ask := func(wish map[string]any) (int, map[string]any, error) {
		body := map[string]any{"name": "agent-8", "sealed": true}
		for k, v := range wish {
			body[k] = v
		}
		raw, _ := json.Marshal(body)
		return r.userCall(http.MethodPost, "/api/sandbox", raw)
	}
	for _, w := range []struct {
		name, rule string
		wish       map[string]any
	}{
		{"another image", "snapshot", map[string]any{"image_hash": "sha256:" + strings.Repeat("0", 64)}},
		{"another place", "regions", map[string]any{"image_hash": image, "regions": []string{"us-east"}}},
		{"a lower price", "max_hourly", map[string]any{"image_hash": image, "max_hourly_micros": 1}},
		{"another provider", "providers", map[string]any{"image_hash": image, "providers": []string{"somebody-else"}}},
	} {
		r.step("a wish for "+w.name+" says what was in the way", func() (string, error) {
			code, out, err := ask(w.wish)
			if err != nil {
				return "", err
			}
			excluded, _ := out["excluded"].(map[string]any)
			if code != 409 || out["error"] != "no_provider" || excluded[w.rule] != float64(1) {
				return "", fmt.Errorf("answered %d %v", code, out)
			}
			return fmt.Sprint(excluded), nil
		})
	}
	r.step("the image alone finds the snapshot, whatever it is called", func() (string, error) {
		code, out, err := ask(map[string]any{"image_hash": image, "sealed_only": true, "regions": []string{offer.Region}})
		if err != nil {
			return "", err
		}
		if code != 200 {
			return "", fmt.Errorf("answered %d %v", code, out)
		}
		s, err := r.getState()
		if err != nil {
			return "", err
		}
		// A sealed create names the snapshot by its id, so that nobody can put
		// another one under the name in between: "s1" is agentdna-base here.
		var sent map[string]any
		if err := json.Unmarshal(s.Creates[len(s.Creates)-1], &sent); err != nil {
			return "", err
		}
		if sent["snapshot"] != "s1" || sent["image_hash"] != nil || sent["regions"] != nil || sent["sealed_only"] != nil {
			return "", fmt.Errorf("Daytona was asked for %v", sent)
		}
		return fmt.Sprint(out["id"]), nil
	})
	r.step("the account sees both sandboxes, their hourly price and what it paid", func() (string, error) {
		var seen string
		err := until(4*time.Minute, func() error {
			code, before, err := r.userCall(http.MethodGet, "/v1/account", nil)
			if err != nil || code != 200 {
				return fmt.Errorf("the account's page answered %d %v %v", code, before, err)
			}
			charged, kept, err := r.spend()
			if err != nil {
				return err
			}
			_, after, err := r.userCall(http.MethodGet, "/v1/account", nil)
			if err != nil {
				return err
			}
			month := func(page map[string]any) int64 {
				spent, _ := page["spent"].(map[string]any)
				n, _ := spent["month_micros"].(float64)
				return int64(n)
			}
			boxes, _ := after["sandboxes"].([]any)
			seen = fmt.Sprintf("%v open, %v an hour, %d shown, %dµ to %dµ paid, %dµ in the windows, %dµ kept by day",
				after["open_orders"], after["running_hourly_micros"], len(boxes), month(before), month(after), charged, kept)
			switch {
			case after["open_orders"] != float64(2) || len(boxes) != 2:
				return errors.New("want two sandboxes: " + seen)
			case after["running_hourly_micros"] != float64(2*offer.Snapshots[0].HourlyMicros):
				return fmt.Errorf("want %d an hour: %s", 2*offer.Snapshots[0].HourlyMicros, seen)
			case charged == 0 || kept != charged || month(before) > kept || month(after) < kept:
				return errors.New("the sums differ: " + seen)
			}
			return nil
		})
		return seen, err
	})
}

// grants: a user's wallet allows an app once, the app orders for it, the user takes it back.
func (r *run) grants() {
	app := detKey("dna-app|kms")
	user, behalf := addr(r.user), "?on_behalf_of="+addr(r.user)
	grant := func(grantee string) (int, map[string]any, error) {
		body, _ := json.Marshal(map[string]any{"actions": []string{"create", "start", "stop", "delete"}, "valid_until": time.Now().Add(time.Hour).Unix()})
		return r.callAbout(r.user, http.MethodPost, "/api/grants", grantee, json.RawMessage(body), body)
	}
	wants := func(code int, word string, f func() (int, map[string]any, error)) func() (string, error) {
		return func() (string, error) {
			before, err := r.getState()
			if err != nil {
				return "", err
			}
			got, out, err := f()
			if err != nil {
				return "", err
			}
			after, err := r.getState()
			if err != nil {
				return "", err
			}
			if got != code || (word != "" && out["error"] != word) {
				return "", fmt.Errorf("answered %d %v, want %d %s", got, out, code, word)
			}
			if code >= 400 && len(after.Creates) != len(before.Creates) {
				return "", errors.New("a refused create reached Daytona")
			}
			return fmt.Sprint(got, " ", out["error"]), nil
		}
	}
	create := func() (int, map[string]any, error) {
		return r.callAs(app, http.MethodPost, "/api/sandbox"+behalf, []byte(`{"snapshot":"agentdna-base","sealed":true,"name":"by-the-app"}`))
	}
	r.step("the broker names the app that may be allowed", func() (string, error) {
		_, raw, err := fetch(r.pinned("broker-app"), http.MethodGet, r.brokerURL()+"/api/info", nil, nil)
		if err != nil {
			return "", err
		}
		var info struct {
			Apps []string `json:"grantee_apps"`
		}
		if json.Unmarshal(raw, &info) != nil || len(info.Apps) != 1 || info.Apps[0] != "dna-app" {
			return "", fmt.Errorf("%s", raw)
		}
		return "", nil
	})
	r.step("without a grant the app orders nothing", wants(403, "no_grant", create))
	r.step("a grant to a stranger is refused", wants(403, "grantee_not_allowed", func() (int, map[string]any, error) { return grant(addr(detKey("stranger"))) }))
	if !r.step("the user allows the app", func() (string, error) {
		code, out, err := grant(addr(app))
		if err != nil || code != 200 || out["app_id"] != "dna-app" {
			return "", fmt.Errorf("answered %d %v %v", code, out, err)
		}
		return "", nil
	}) {
		return
	}
	box := ""
	if !r.step("the app orders a sandbox for the user", func() (string, error) {
		code, out, err := create()
		box, _ = out["id"].(string)
		if err != nil || code != 200 || box == "" {
			return "", fmt.Errorf("answered %d %v %v", code, out, err)
		}
		s, err := r.getState()
		if err != nil {
			return "", err
		}
		if owner := s.Sandboxes[box].Labels["daytona-owner"]; owner != "acct:"+account {
			return "", fmt.Errorf("the sandbox belongs to %q", owner)
		}
		return box, nil
	}) {
		return
	}
	about := func(action string) func() (int, map[string]any, error) {
		return func() (int, map[string]any, error) {
			if action == "" {
				return r.callAs(app, http.MethodDelete, "/api/sandbox/"+box, nil)
			}
			return r.callAs(app, http.MethodPost, "/api/sandbox/"+box+"/"+action, nil)
		}
	}
	r.step("the user sees both sandboxes and who ordered which", func() (string, error) {
		code, page, err := r.userCall(http.MethodGet, "/v1/account", nil)
		if err != nil || code != 200 {
			return "", fmt.Errorf("answered %d %v %v", code, page, err)
		}
		by := map[string]any{}
		boxes, _ := page["sandboxes"].([]any)
		for _, b := range boxes {
			one, _ := b.(map[string]any)
			id, _ := one["id"].(string)
			by[id] = one["ordered_by"]
		}
		if len(by) != 2 || by[box] != "dna-app" || by[r.sandbox] != nil {
			return "", fmt.Errorf("ordered by: %v", by)
		}
		return "", nil
	})
	r.step("the app does not touch what the user ordered", wants(404, "not_found", func() (int, map[string]any, error) {
		return r.callAs(app, http.MethodPost, "/api/sandbox/"+r.sandbox+"/stop", nil)
	}))
	r.step("the app asks for the user's account and learns no more than it needs", func() (string, error) {
		code, out, err := r.callAs(app, http.MethodGet, "/v1/account"+behalf, nil)
		if err != nil || code != 200 || out["serve"] != true || len(out) != 3 {
			return "", fmt.Errorf("answered %d %v %v", code, out, err)
		}
		return fmt.Sprint(out), nil
	})
	r.step("its minutes are charged to the user's key", func() (string, error) {
		code, page, err := r.userCall(http.MethodGet, "/v1/account", nil)
		if err != nil || code != 200 || page["key_id"] == nil {
			return "", fmt.Errorf("the user's account answered %d %v %v", code, page, err)
		}
		var seen string
		err = until(4*time.Minute, func() error {
			dir, err := r.copyDB()
			if err != nil {
				return err
			}
			defer os.RemoveAll(dir)
			db, err := sql.Open("sqlite", filepath.Join(dir, "acctbroker.db"))
			if err != nil {
				return err
			}
			defer db.Close()
			var items, others, micros int64
			err = db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(json_extract(e.value,'$.key_id') != ?),0), COALESCE(SUM(json_extract(e.value,'$.amount_micros')),0)
				FROM usage_windows w, json_each(w.account_items) e WHERE w.sandbox_id=?`, page["key_id"], box).Scan(&items, &others, &micros)
			if err != nil {
				return err
			}
			seen = fmt.Sprintf("%d items, %dµ, %d for another key", items, micros, others)
			if micros == 0 || others != 0 {
				return errors.New(seen)
			}
			return nil
		})
		return seen, err
	})
	r.step("the app stops and starts it", func() (string, error) {
		for _, action := range []string{"stop", "start"} {
			var code int
			var out map[string]any
			err := until(time.Minute, func() (err error) {
				if code, out, err = about(action)(); err == nil && code != 200 {
					err = fmt.Errorf("%s answered %d %v", action, code, out)
				}
				return err
			})
			if err != nil {
				return "", err
			}
		}
		return "", nil
	})
	r.step("the grant outlives a restart of the broker", func() (string, error) {
		if err := r.restart("broker"); err != nil {
			return "", err
		}
		return "", until(time.Minute, func() error {
			code, out, err := r.callAs(app, http.MethodGet, "/v1/account"+behalf, nil)
			if err == nil && code != 200 {
				err = fmt.Errorf("answered %d %v", code, out)
			}
			return err
		})
	})
	r.step("the user takes the grant back", func() (string, error) {
		code, out, err := r.callAbout(r.user, http.MethodDelete, "/api/grants/"+addr(app), addr(app), map[string]any{}, nil)
		if err != nil || code != 200 || out["revoked"] != true {
			return "", fmt.Errorf("answered %d %v %v", code, out, err)
		}
		return "", nil
	})
	r.step("then the app creates nothing", wants(403, "no_grant", create))
	r.step("then the app stops it", wants(200, "", about("stop")))
	r.step("then the app starts nothing", wants(403, "no_grant", about("start")))
	r.step("then the app deletes it", func() (string, error) {
		return "", until(time.Minute, func() error {
			code, out, err := about("")()
			if err != nil || (code != 200 && code != 202 && code != 404) {
				return fmt.Errorf("answered %d %v %v", code, out, err)
			}
			s, err := r.getState()
			if err != nil {
				return err
			}
			if _, there := s.Sandboxes[box]; there {
				return errors.New("the sandbox is still at Daytona")
			}
			return nil
		})
	})
	r.step("the log has a line for each create and start of the app", func() (string, error) {
		log := r.logs("broker", 100000)
		n := 0
		for _, l := range strings.Split(log, "\n") {
			if strings.Contains(l, "an app acted for a key") && strings.Contains(l, "dna-app") && strings.Contains(l, user) {
				n++
			}
		}
		if n != 2 {
			return "", fmt.Errorf("%d lines, want one for the create and one for the start", n)
		}
		return "", nil
	})
}

// record writes down what both real programs answer to an app that orders for
// users, for the tests of the programs on the other side.
func (r *run) record() {
	app, poor, stranger := detKey("dna-app|kms"), detKey("poor"), detKey("no-account")
	behalf := func(k *ecdsa.PrivateKey) string { return "?on_behalf_of=" + addr(k) }
	type call struct {
		Name   string `json:"name"`
		Method string `json:"method"`
		Path   string `json:"path"`
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	var calls []call
	keep := func(name, method, path string, code int, raw []byte, err error) error {
		if err == nil {
			calls = append(calls, call{name, method, path, code, string(raw)})
		}
		return err
	}
	open := func(name, app, url, path string) error {
		code, raw, err := fetch(r.pinned(app), http.MethodGet, url+path, nil, nil)
		return keep(name, http.MethodGet, path, code, raw, err)
	}
	ask := func(name string, key *ecdsa.PrivateKey, method, path, resource string, payload any, body []byte) (int, []byte, error) {
		code, raw, err := r.callRaw(key, method, path, resource, payload, body)
		return code, raw, keep(name, method, path, code, raw, err)
	}
	do := func(name string, key *ecdsa.PrivateKey, method, path string, body []byte, want int) error {
		code, raw, err := ask(name, key, method, path, "", map[string]any{}, body)
		if err == nil && code != want {
			err = fmt.Errorf("%s answered %d %s, want %d", name, code, raw, want)
		}
		return err
	}
	allow := func(name string, key *ecdsa.PrivateKey) error {
		body, _ := json.Marshal(map[string]any{"actions": []string{"create", "start", "stop", "delete"}, "valid_until": time.Now().Add(time.Hour).Unix()})
		code, raw, err := ask(name, key, http.MethodPost, "/api/grants", addr(app), json.RawMessage(body), body)
		if err == nil && code != 200 {
			err = fmt.Errorf("%s answered %d %s", name, code, raw)
		}
		return err
	}
	order := func(extra string) []byte {
		return []byte(`{"snapshot":"agentdna-base","sealed":true,"sealed_only":true,"name":"recorded","providers":["prov-app"],"publicPorts":[8080],"env":{"API_KEY":"k-1"}` + extra + `}`)
	}
	seal := `,"seal_id":"` + strings.Repeat("7a", 32) + `"`
	box := ""
	about := func(name string, method, action string, want ...int) error {
		path := "/api/sandbox/" + box + action
		return until(time.Minute, func() error {
			code, raw, err := r.callRaw(app, method, path, box, map[string]any{}, nil)
			if err != nil {
				return err
			}
			for _, w := range want {
				if code == w {
					return keep(name, method, path, code, raw, nil)
				}
			}
			return fmt.Errorf("%s answered %d %s", name, code, raw)
		})
	}
	r.step("every answer is written down", func() (string, error) {
		for _, f := range []func() error{
			func() error { return open("broker info", "broker-app", r.brokerURL(), "/api/info") },
			func() error { return open("provider info", "prov-app", r.providerURL(), "/api/info") },
			func() error { return open("price list", "broker-app", r.brokerURL(), "/v1/listings") },
			func() error { return open("statement", "prov-app", r.providerURL(), "/api/attestor-tls") },
			func() error {
				return open("a path the broker does not have", "broker-app", r.brokerURL(), "/api/nothing")
			},
			func() error {
				return do("no grant to look up", app, http.MethodGet, "/api/grants/"+addr(r.user)+"/"+addr(app), nil, 404)
			},
			func() error {
				return do("create without a grant", app, http.MethodPost, "/api/sandbox"+behalf(r.user), order(seal), 403)
			},
			func() error {
				return do("account without a grant", app, http.MethodGet, "/v1/account"+behalf(r.user), nil, 403)
			},
			func() error { return allow("the owner allows the app", r.user) },
			func() error {
				return do("the grant", app, http.MethodGet, "/api/grants/"+addr(r.user)+"/"+addr(app), nil, 200)
			},
			func() error {
				return do("account that serves", app, http.MethodGet, "/v1/account"+behalf(r.user), nil, 200)
			},
			func() error {
				code, raw, err := ask("create", app, http.MethodPost, "/api/sandbox"+behalf(r.user), "", map[string]any{}, order(seal))
				var out struct {
					ID string `json:"id"`
				}
				if err == nil && (code != 200 || json.Unmarshal(raw, &out) != nil || out.ID == "") {
					err = fmt.Errorf("create answered %d %s", code, raw)
				}
				box = out.ID
				return err
			},
			func() error { return about("sandbox that runs", http.MethodGet, "", 200) },
			func() error {
				return do("sandboxes ordered for the user", app, http.MethodGet, "/api/sandbox"+behalf(r.user), nil, 200)
			},
			func() error { return about("stop", http.MethodPost, "/stop", 200) },
			func() error { return about("sandbox that is stopped", http.MethodGet, "", 200) },
			func() error { return about("start", http.MethodPost, "/start", 200) },
			func() error {
				return do("nobody offers the image", app, http.MethodPost, "/api/sandbox"+behalf(r.user), order(`,"image_hash":"sha256:`+strings.Repeat("ab", 32)+`"`), 409)
			},
			func() error {
				return do("a sandbox of somebody else", app, http.MethodGet, "/api/sandbox/"+r.sandbox, nil, 404)
			},
			func() error {
				return do("the wrong word for the payer", app, http.MethodGet, "/v1/account?on_behalf_of=0x12", nil, 400)
			},
			func() error { return allow("an owner without money allows the app", poor) },
			func() error {
				return do("account that has no money", app, http.MethodGet, "/v1/account"+behalf(poor), nil, 200)
			},
			func() error {
				return do("create without money", app, http.MethodPost, "/api/sandbox"+behalf(poor), order(seal), 403)
			},
			func() error {
				code, raw, err := r.callRaw(stranger, http.MethodGet, "/v1/account", "", map[string]any{}, nil)
				return keep("a wallet without an account", http.MethodGet, "/v1/account", code, raw, err)
			},
			func() error {
				body, _ := json.Marshal(map[string]any{"actions": []string{"create"}, "valid_until": time.Now().Add(time.Hour).Unix()})
				_, _, err := ask("a grant to somebody who may not have one", r.user, http.MethodPost, "/api/grants", addr(stranger), json.RawMessage(body), body)
				return err
			},
			func() error {
				code, raw, err := ask("the owner takes the grant back", r.user, http.MethodDelete, "/api/grants/"+addr(app), addr(app), map[string]any{}, nil)
				if err == nil && code != 200 {
					err = fmt.Errorf("revocation answered %d %s", code, raw)
				}
				return err
			},
			func() error { return about("start without a grant", http.MethodPost, "/start", 403) },
			func() error { return about("delete", http.MethodDelete, "", 200, 202) },
			func() error { return about("sandbox that is gone", http.MethodGet, "", 404) },
			func() error { return about("delete once more", http.MethodDelete, "", 200, 202, 404) },
		} {
			if err := f(); err != nil {
				return fmt.Sprintf("%d calls so far", len(calls)), err
			}
		}
		out, _ := json.MarshalIndent(map[string]any{"app": addr(app), "user": addr(r.user), "poor": addr(poor), "calls": calls}, "", "  ")
		return fmt.Sprintf("%d calls", len(calls)), os.WriteFile(filepath.Join(r.dir, "recorded.json"), append(out, '\n'), 0o644)
	})
}

func (r *run) spend() (charged, kept int64, err error) {
	dir, err := r.copyDB()
	if err != nil {
		return 0, 0, err
	}
	defer os.RemoveAll(dir)
	db, err := sql.Open("sqlite", filepath.Join(dir, "acctbroker.db"))
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COALESCE(SUM(json_extract(e.value,'$.amount_micros')),0) FROM usage_windows, json_each(account_items) e`).Scan(&charged); err != nil {
		return 0, 0, err
	}
	err = db.QueryRow(`SELECT COALESCE(SUM(micros),0) FROM account_spend`).Scan(&kept)
	return charged, kept, err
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
	only := flag.String("suites", "billing,restarts,outages,creates,entry,wishes,grants", "suites to run, each in its own environment, side by side")
	minutes := flag.Int("minutes", 3, "full minutes to bill before checking")
	outage := flag.Duration("outage", 5*time.Minute, "how long the identity lookup stays down")
	keep := flag.Bool("keep", false, "leave the environments running")
	at := flag.Int("at", 0, "first network index, to run beside another drive")
	flag.Parse()
	dir, err := filepath.Abs("test/prodmode")
	if err != nil {
		panic(err)
	}
	user := detKey("user")
	fake, _ := json.MarshalIndent(map[string]any{
		"keys": map[string]any{addr(user): map[string]any{"account_id": account, "principal_id": "pr-1", "products": []string{"sandbox"}},
			addr(detKey("poor")): map[string]any{"account_id": "acc-2", "principal_id": "pr-2", "products": []string{"sandbox"}}},
		"balances": map[string]any{account: 1000000000, "acc-2": 0},
	}, "", " ")
	if err := os.WriteFile(filepath.Join(dir, "account.json"), append(fake, '\n'), 0o644); err != nil {
		panic(err)
	}
	all := map[string]func(*run){"billing": (*run).billing, "restarts": (*run).restarts, "outages": (*run).outages, "creates": (*run).creates, "entry": (*run).entry, "wishes": (*run).wishes, "grants": (*run).grants, "record": (*run).record}
	var runs []*run
	for i, name := range strings.Split(*only, ",") {
		if all[name] == nil {
			fmt.Println("no such suite:", name)
			os.Exit(2)
		}
		runs = append(runs, &run{dir: dir, suite: name, net: fmt.Sprintf("45.90.%d", 11+*at+i), port: 18420 + 10*(*at+i),
			user: user, owner: detKey("owner"), minutes: *minutes, outage: *outage, list: filepath.Join(dir, "approved-"+name+".json")})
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
