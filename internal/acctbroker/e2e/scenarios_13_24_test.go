package e2e_test

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

func (e *env) userAs(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte) (int, map[string]any) {
	t.Helper()
	hdr, err := e.signUserAs(key, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, e.brokerURL()+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		out = map[string]any{"raw": string(raw)}
	}
	return resp.StatusCode, out
}

func (e *env) user(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	return e.userAs(t, e.private.userKey, method, path, []byte(body))
}

func (e *env) placed(t *testing.T, body string) string {
	t.Helper()
	code, out := e.user(t, http.MethodPost, "/api/sandbox", body)
	id, _ := out["id"].(string)
	if code != http.StatusOK || id == "" {
		t.Fatalf("create %s: %d %v", body, code, out)
	}
	return id
}

func (e *env) orderOf(t *testing.T, id string) acctbroker.Order {
	t.Helper()
	return e.orderIn(t, acctID, id)
}

func (e *env) orderIn(t *testing.T, account, id string) acctbroker.Order {
	t.Helper()
	orders, err := e.brok.store.ListOrdersByAccount(t.Context(), account)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.SandboxID == id {
			return o
		}
	}
	t.Fatalf("no order for %s", id)
	return acctbroker.Order{}
}

func (e *env) fullWindow(cpu, mem, disk int64) int64 {
	return appauth.Amount(cpu*60*1000, e.rate.CPUKSecMicros) + appauth.Amount(mem*60*1000, e.rate.MemGBKSecMicros) +
		appauth.Amount(disk*1000, e.rate.DiskGBKMinMicros)
}

type reportedItem struct {
	Window  int64
	RunSecs int64  `json:"run_secs"`
	Present bool   `json:"present"`
	Closed  bool   `json:"closed"`
	ID      string `json:"sandbox_id"`
	OrderID string `json:"order_id"`
}

func (e *env) items(t *testing.T, id string) []reportedItem {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []reportedItem
	for _, raw := range e.usageReports {
		var rep struct {
			WindowStart int64          `json:"window_start"`
			Items       []reportedItem `json:"items"`
		}
		if err := json.Unmarshal([]byte(raw), &rep); err != nil {
			t.Fatal(err)
		}
		for _, it := range rep.Items {
			if it.ID == id {
				it.Window = rep.WindowStart
				out = append(out, it)
			}
		}
	}
	return out
}

func closedItems(items []reportedItem) int {
	n := 0
	for _, it := range items {
		if it.Closed {
			n++
		}
	}
	return n
}

func TestS13OnlyProviderFieldsReachTheProvider(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1","providers":["prov-app"],"size":{"cpu":2,"mem_gb":4,"disk_gb":10},`+
		`"max_rate":{"cpu_ksec_micros":1000,"mem_gb_ksec_micros":2000,"disk_gb_kmin_micros":3000},"max_hourly_micros":100000000}`)
	e.mu.Lock()
	got := string(e.createBodies[len(e.createBodies)-1])
	e.mu.Unlock()
	if got != `{"snapshot":"snap-1"}` {
		t.Fatalf("the provider received %s, want only the snapshot", got)
	}
	if o := e.orderOf(t, id); o.CPU != 2 || o.MemGB != 4 || o.DiskGB != 10 {
		t.Fatalf("order size = %d/%d/%d, want the snapshot's 2/4/10", o.CPU, o.MemGB, o.DiskGB)
	}
	e.runFor(time.Minute)
	threeMinuteBilling(t, e, id)
}

func TestS14SizeSelector(t *testing.T) {
	e := readyEnv(t)
	e.placed(t, `{"snapshot":"snap-1","size":{"cpu":2,"mem_gb":4,"disk_gb":10}}`)
	before := e.daytonaF.createCount()
	code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1","size":{"cpu":4,"mem_gb":4,"disk_gb":10}}`)
	excluded, _ := out["excluded"].(map[string]any)
	if code != http.StatusConflict || out["error"] != "no_provider" || excluded["snapshot"] != float64(1) {
		t.Fatalf("a size nobody advertises: %d %v, want 409 no_provider with one provider excluded by the snapshot", code, out)
	}
	if n := e.daytonaF.createCount(); n != before {
		t.Fatalf("%d creates reached Daytona for a refused size", n-before)
	}
}

func TestS15UnknownAndInactiveSnapshot(t *testing.T) {
	e := readyEnv(t)
	e.daytonaF.setSnapshot(daytona.Snapshot{ID: "old", Name: "old", CPU: 1, Mem: 1, Disk: 5, State: "inactive"})
	if err := e.brok.broker.RefreshListings(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nobody-has-this", "old"} {
		code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"`+name+`"}`)
		if code != http.StatusConflict || out["error"] != "no_provider" {
			t.Fatalf("snapshot %s: %d %v, want 409 no_provider", name, code, out)
		}
	}
	if n := e.daytonaF.createCount(); n != 0 {
		t.Fatalf("%d creates reached Daytona", n)
	}
}

func TestS16SizeFieldsAreRefused(t *testing.T) {
	e := readyEnv(t)
	for _, f := range []string{"cpu", "mem_gb", "disk_gb", "memory", "disk"} {
		code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1","`+f+`":1}`)
		msg, _ := out["error"].(string)
		if code != http.StatusBadRequest || out["field"] != f || !strings.Contains(msg, "snapshot") || !strings.Contains(msg, "size") {
			t.Fatalf("%s: %d %v, want 400 naming the field, snapshot and size", f, code, out)
		}
	}
	if n := e.daytonaF.createCount(); n != 0 {
		t.Fatalf("%d creates reached Daytona", n)
	}
}

func TestS17SnapshotChangesSize(t *testing.T) {
	e := readyEnv(t)
	first := e.placed(t, `{"snapshot":"snap-1"}`)
	e.daytonaF.setSnapshot(daytona.Snapshot{ID: "snap-1", Name: "snap-1", CPU: 4, Mem: 8, Disk: 20, State: "active"})
	if err := e.brok.broker.RefreshListings(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := e.placed(t, `{"snapshot":"snap-1"}`)
	if o := e.orderOf(t, first); o.CPU != 2 || o.MemGB != 4 || o.DiskGB != 10 {
		t.Fatalf("the first order became %d/%d/%d", o.CPU, o.MemGB, o.DiskGB)
	}
	if o := e.orderOf(t, second); o.CPU != 4 || o.MemGB != 8 || o.DiskGB != 20 {
		t.Fatalf("the second order is %d/%d/%d, want 4/8/20", o.CPU, o.MemGB, o.DiskGB)
	}
	e.runFor(time.Minute)
	b0 := e.balance()
	e.runFor(2 * time.Minute)
	want := 2 * (e.fullWindow(2, 4, 10) + e.fullWindow(4, 8, 20))
	if billed := b0 - e.balance(); billed != want {
		t.Fatalf("billed %d for two minutes of both sizes, want %d", billed, want)
	}
}

func TestS19DeleteAtAWindowsEdge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before time.Duration
	}{{"exactly on the boundary", 2 * time.Minute}, {"between the last sample and the boundary", 105 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			e := readyEnv(t)
			id := e.placed(t, `{"snapshot":"snap-1"}`)
			e.runFor(tc.before)
			if code, out := e.user(t, http.MethodDelete, "/api/sandbox/"+id, ""); code != http.StatusOK {
				t.Fatalf("delete: %d %v", code, out)
			}
			e.daytonaF.clearDestroying(id)
			e.runFor(3 * time.Minute)
			settled := startBalance - e.balance()
			items := e.items(t, id)
			t.Logf("items %+v, billed %d (a full minute is %d)", items, settled, e.fullWindow(2, 4, 10))
			if n := closedItems(items); n != 1 || !items[len(items)-1].Closed {
				t.Fatalf("%d closed items, want exactly one, the last", n)
			}
			if limit := 2*e.fullWindow(2, 4, 10) + e.fullWindow(0, 0, 10); settled > limit || settled == 0 {
				t.Fatalf("billed %d, want more than nothing and at most %d", settled, limit)
			}
			if o := e.orderOf(t, id); o.State != acctbroker.OrderClosed {
				t.Fatalf("order state = %s", o.State)
			}
			e.runFor(5 * time.Minute)
			if after := startBalance - e.balance(); after != settled {
				t.Fatalf("%d more billed after the closed item", after-settled)
			}
		})
	}
}

func (e *env) adminDo(t *testing.T, method, path, resourceID, body string) (int, map[string]any) {
	t.Helper()
	msg, _ := json.Marshal(auth.SignedRequest{
		Action: method + ":" + path, BodySHA256: appauth.BodySum([]byte(body)), ExpiresAt: time.Now().Add(2 * time.Minute).Unix(),
		Nonce: uuid.NewString(), Payload: json.RawMessage(`{}`), Provider: "0x00000000000000000000000000000000000000aa", ResourceID: resourceID,
	})
	sig, err := crypto.Sign(appauth.HashMessage(msg), e.private.ownerKey)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, e.providerURL()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Wallet-Address", e.private.ownerAddr)
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(msg))
	req.Header.Set("X-Wallet-Signature", hex.EncodeToString(sig))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestS20AdminRetire(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	order := e.orderOf(t, id)
	e.runFor(time.Minute)
	e.daytonaF.removeBehindTheBack(id)
	e.daytonaF.fail(http.MethodGet, "/api/sandbox/"+id, 1000)
	e.runFor(2 * time.Minute)
	if o := e.orderOf(t, id); o.State != acctbroker.OrderOpen {
		t.Fatalf("the order is %s although nobody could confirm the sandbox is gone", o.State)
	}
	path := "/api/account/orders/" + order.ID + "/retire"
	if code, out := e.adminDo(t, http.MethodPost, path, order.ID, `{"reason":"looks gone"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("retire without force while the lookup fails: %d %v, want 503", code, out)
	}
	code, out := e.adminDo(t, http.MethodPost, path, order.ID, `{"reason":"sandbox lost with its disk","force":true}`)
	if code != http.StatusOK {
		t.Fatalf("retire: %d %v", code, out)
	}
	e.runFor(3 * time.Minute)
	items := e.items(t, id)
	if n := closedItems(items); n != 1 {
		t.Fatalf("%d closed items after the retire, want one: %+v", n, items)
	}
	if o := e.orderOf(t, id); o.State != acctbroker.OrderClosed {
		t.Fatalf("order state after the retire = %s, want closed", o.State)
	}
	settled := e.balance()
	e.runFor(3 * time.Minute)
	if e.balance() != settled {
		t.Fatalf("%d billed after the retire", settled-e.balance())
	}
}

func TestS21CreateFieldsArriveUnchanged(t *testing.T) {
	e := readyEnv(t)
	env := `{"KEY":"v-1","EMPTY":"","MULTI":"a\nb","ACCENT":"\u00e9 é","QUOTE":"\"x\"", "n":"1"}`
	e.placed(t, `{"snapshot":"snap-1", "env": `+env+`,"name":"agent-7","labels":{"team":"x"},"publicPorts":[8080,3000]}`)
	e.mu.Lock()
	atProvider := e.createBodies[len(e.createBodies)-1]
	e.mu.Unlock()
	if !bytes.Contains(atProvider, []byte(`"env":`+env)) {
		t.Fatalf("the provider received %s, want env byte for byte", atProvider)
	}
	var sent, got struct {
		Env         map[string]string `json:"env"`
		Name        string            `json:"name"`
		PublicPorts []int             `json:"publicPorts"`
	}
	json.Unmarshal([]byte(`{"env":`+env+`}`), &sent)
	if err := json.Unmarshal(e.daytonaF.lastCreate(), &got); err != nil {
		t.Fatal(err)
	}
	for k, v := range sent.Env {
		if got.Env[k] != v {
			t.Fatalf("env %s at Daytona = %q, want %q", k, got.Env[k], v)
		}
	}
	if len(got.Env) != len(sent.Env) || got.Name != "agent-7" || len(got.PublicPorts) != 2 {
		t.Fatalf("Daytona received env %v name %q ports %v", got.Env, got.Name, got.PublicPorts)
	}
}

func TestS22DeleteWhileTheProviderIsUnreachable(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	e.runFor(2 * time.Minute)
	e.provDown.Store(true)
	code, out := e.user(t, http.MethodDelete, "/api/sandbox/"+id, "")
	t.Logf("delete with the provider unreachable: %d %v", code, out)
	if o := e.orderOf(t, id); o.State != acctbroker.OrderClosed {
		t.Fatalf("order state = %s, want closed at once", o.State)
	}
	if code, _ := e.user(t, http.MethodPost, "/api/sandbox/"+id+"/start", ""); code != http.StatusNotFound {
		t.Fatalf("start after the delete: %d, want 404", code)
	}
	closedAt := startBalance - e.balance()
	e.runFor(5 * time.Minute)
	e.provDown.Store(false)
	e.runFor(10 * time.Minute)
	if st := e.daytonaF.state(id); st != "gone" {
		t.Fatalf("the sandbox is %s ten minutes after the provider came back", st)
	}
	after := startBalance - e.balance() - closedAt
	t.Logf("billed after the delete: %d (a full minute is %d)", after, e.fullWindow(2, 4, 10))
	if after > 3*e.fullWindow(0, 0, 10) {
		t.Fatalf("billed %d after the user's delete, want no run time and at most three minutes of disk", after)
	}
}

func TestS23ProviderLosesItsRedis(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	e.runFor(3 * time.Minute)
	e.private.mr.FlushAll()
	e.startProvider()
	b1 := e.balance()
	e.runFor(5 * time.Minute)
	windows := float64(b1-e.balance()) / float64(e.fullWindow(2, 4, 10))
	t.Logf("%.2f windows billed in the five minutes after the loss", windows)
	if windows > 5 || windows < 3 {
		t.Fatalf("%.2f windows billed in five minutes, want 3 to 5", windows)
	}
	seen := map[int64]bool{}
	for _, it := range e.items(t, id) {
		if seen[it.Window] {
			t.Fatalf("window %d reported twice", it.Window)
		}
		seen[it.Window] = true
	}
	if code, out := e.user(t, http.MethodDelete, "/api/sandbox/"+id, ""); code != http.StatusOK {
		t.Fatalf("delete after the loss: %d %v", code, out)
	}
	e.daytonaF.clearDestroying(id)
	e.runFor(3 * time.Minute)
	settled := e.balance()
	e.runFor(3 * time.Minute)
	if e.balance() != settled {
		t.Fatalf("%d billed after the delete", settled-e.balance())
	}
}

func TestS24WhoMayTouchASandbox(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	e.runFor(time.Minute)
	other := e.private.otherKey
	for _, c := range [][2]string{{"GET", ""}, {"POST", "/stop"}, {"POST", "/start"}, {"POST", "/archive"}, {"DELETE", ""}} {
		if code, out := e.userAs(t, other, c[0], "/api/sandbox/"+id+c[1], nil); code != http.StatusNotFound {
			t.Fatalf("another account's %s %s: %d %v, want 404", c[0], c[1], code, out)
		}
	}
	if _, out := e.userAs(t, other, http.MethodGet, "/api/sandbox", nil); strings.TrimSpace(fmt.Sprint(out["raw"])) != "[]" {
		t.Fatalf("another account's list = %v", out)
	}
	stranger, _ := crypto.GenerateKey()
	if code, out := e.userAs(t, stranger, http.MethodGet, "/api/sandbox/"+id, nil); code != http.StatusForbidden || out["error"] != "unknown_key" {
		t.Errorf("a key account does not know: %d %v, want 403 unknown_key", code, out)
	}
	if st := e.daytonaF.state(id); st != "started" {
		t.Fatalf("the sandbox is %s after the refused calls", st)
	}
	second := e.private.secondKey
	if code, out := e.userAs(t, second, http.MethodPost, "/api/sandbox/"+id+"/stop", nil); code != http.StatusOK || e.daytonaF.state(id) != "stopped" {
		t.Fatalf("a second key of the account: stop %d %v, state %s", code, out, e.daytonaF.state(id))
	}
	if o := e.orderOf(t, id); o.PrincipalID != principalID || o.KeyID != e.private.userAddr {
		t.Fatalf("the order now belongs to %s/%s, want the key that placed it", o.PrincipalID, o.KeyID)
	}
	if code, out := e.userAs(t, second, http.MethodDelete, "/api/sandbox/"+id, nil); code != http.StatusOK || e.daytonaF.state(id) != "gone" {
		t.Fatalf("a second key of the account: delete %d %v, state %s", code, out, e.daytonaF.state(id))
	}
}

func TestS25ContainerDiesAtItsStart(t *testing.T) {
	e := readyEnv(t)
	e.daytonaF.setDieAtStart(true)
	code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1"}`)
	if code != http.StatusBadRequest || out["error"] != "Sandbox failed to start: container exited" {
		t.Errorf("a container that dies at its start: %d %v, want 400 with Daytona's cause", code, out)
	}
	e.daytonaF.setDieAtStart(false)
	e.runFor(10 * time.Minute)
	if n := e.daytonaF.count(); n != 0 {
		t.Errorf("%d sandboxes left at the provider that the user can neither see nor delete", n)
	}
	if billed := startBalance - e.balance(); billed != 0 {
		t.Fatalf("billed %d for a create that failed", billed)
	}
}

func (e *env) lostAnswer(t *testing.T, dies bool) {
	t.Helper()
	e.loseCreateAnswers.Store(1)
	e.daytonaF.setDieAtStart(dies)
	before := e.daytonaF.createCount()
	code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1"}`)
	if n := e.daytonaF.createCount() - before; code < 500 || n != 1 {
		t.Fatalf("the user got %d %v after %d creates, want a 5xx after one create whose answer was lost", code, out, n)
	}
	e.runFor(45 * time.Minute)
	if n := e.daytonaF.createCount() - before; n > 2 {
		t.Errorf("one user create reached the runtime %d times, want the create and at most one repeat", n)
	}
	if n := e.daytonaF.count(); n != 0 {
		t.Errorf("%d sandboxes left at the provider that the user can neither see nor delete", n)
	}
	if billed := startBalance - e.balance(); billed != 0 {
		t.Errorf("billed %d for a create the user never got", billed)
	}
}

func TestS26AnswerLostAfterTheCreate(t *testing.T) {
	readyEnv(t).lostAnswer(t, false)
}

func TestS27AnswerLostAndContainerDies(t *testing.T) {
	readyEnv(t).lostAnswer(t, true)
}
