package appcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func hash(c string) string  { return strings.Repeat(c, 96) }
func image(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func release(name, code string) Release {
	return Release{Name: name, ComposeHash: hash(code), Images: map[string]string{"sandbox": image(code), "db": image("0")},
		Files: map[string]string{"config.yaml": hash("c")}, FreeFiles: []string{".env"}}
}

func start(at int64, code string) Start {
	return Start{At: at, Result: "success", Proven: true, ComposeHash: hash(code),
		Images: map[string]string{"sandbox": image(code), "db": image("0")},
		Files:  map[string]string{"config.yaml": hash("c"), ".env": hash("9")}}
}

func with(s Start, change func(*Start)) Start {
	s.Images, s.Files = clone(s.Images), clone(s.Files)
	change(&s)
	return s
}

func clone(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func TestJudge(t *testing.T) {
	old, now := release("v1", "1"), release("v2", "2")
	old.Retired = true
	list := &List{Releases: []Release{old, now, release("v3", "3")}}
	node := func(starts ...Start) Running { return Running{Nodes: []Node{{Signer: "0xa", Starts: starts}}} }
	for name, c := range map[string]struct {
		running  Running
		approved bool
		code     string
		why      string
	}{
		"the approved release":                       {node(start(5, "2")), true, "v2", ""},
		"upgraded from a retired one":                {node(start(5, "1"), start(9, "2")), true, "v2", ""},
		"order of the answer does not count":         {node(start(9, "2"), start(5, "1")), true, "v2", ""},
		"back on the retired one":                    {node(start(5, "2"), start(9, "1")), false, "", "0xa: runs v1, which is retired"},
		"unknown code before the approved one":       {node(start(5, "7"), start(9, "2")), false, "", "0xa: a start of code that is not approved"},
		"unknown code after it":                      {node(start(5, "2"), start(9, "7")), false, "", "0xa: a start of code that is not approved"},
		"unknown code that failed to start":          {node(start(5, "2"), with(start(3, "7"), func(s *Start) { s.Result = "failed" })), false, "", "0xa: a start of code that is not approved"},
		"the last start failed":                      {node(start(5, "2"), with(start(9, "2"), func(s *Start) { s.Result = "failed" })), false, "", "0xa: the last start failed"},
		"an earlier start failed":                    {node(start(9, "2"), with(start(5, "2"), func(s *Start) { s.Result = "failed" })), true, "v2", ""},
		"two in the same second, one unknown":        {node(start(9, "2"), start(9, "7")), false, "", "0xa: a start of code that is not approved"},
		"a start that is not proven":                 {node(start(9, "2"), Start{}), false, "", "0xa: a start that the scan could not prove"},
		"no start":                                   {node(), false, "", "0xa: no measured start"},
		"no machine":                                 {Running{}, false, "", "no machine"},
		"another image of one service":               {node(with(start(9, "2"), func(s *Start) { s.Images["db"] = image("8") })), false, "", "0xa: a start of code that is not approved"},
		"one service more":                           {node(with(start(9, "2"), func(s *Start) { s.Images["shell"] = image("8") })), false, "", "0xa: a start of code that is not approved"},
		"one service less":                           {node(with(start(9, "2"), func(s *Start) { delete(s.Images, "db") })), false, "", "0xa: a start of code that is not approved"},
		"a fixed file changed":                       {node(with(start(9, "2"), func(s *Start) { s.Files["config.yaml"] = hash("d") })), false, "", "0xa: a start of code that is not approved"},
		"a fixed file missing":                       {node(with(start(9, "2"), func(s *Start) { delete(s.Files, "config.yaml") })), false, "", "0xa: a start of code that is not approved"},
		"a file nobody named":                        {node(with(start(9, "2"), func(s *Start) { s.Files["hook.sh"] = hash("d") })), false, "", "0xa: a start of code that is not approved"},
		"a free file changed":                        {node(with(start(9, "2"), func(s *Start) { s.Files[".env"] = hash("d") })), true, "v2", ""},
		"a free file missing":                        {node(with(start(9, "2"), func(s *Start) { delete(s.Files, ".env") })), true, "v2", ""},
		"two machines during an upgrade":             {Running{Nodes: []Node{{Signer: "0xa", Starts: []Start{start(9, "2")}}, {Signer: "0xb", Starts: []Start{start(9, "3")}}}}, true, "v2, v3", ""},
		"two machines, one with something else":      {Running{Nodes: []Node{{Signer: "0xa", Starts: []Start{start(9, "2")}}, {Signer: "0xb", Starts: []Start{start(9, "7")}}}}, false, "", "0xb: a start of code that is not approved"},
		"two machines, one that has started nothing": {Running{Nodes: []Node{{Signer: "0xa", Starts: []Start{start(9, "2")}}, {Signer: "0xb"}}}, false, "", "0xb: no measured start"},
	} {
		v := list.Judge(c.running)
		if v.Approved != c.approved || v.Name != c.code || v.Why != c.why {
			t.Errorf("%s: approved %v, code %q, why %q; want %v, %q, %q", name, v.Approved, v.Name, v.Why, c.approved, c.code, c.why)
		}
	}
	if v := (&List{}).Judge(node(start(5, "2"))); v.Approved || len(v.Newest) != 1 || v.Newest[0].Node != "0xa" || v.Newest[0].Release != "" || v.Newest[0].ComposeHash != hash("2") {
		t.Errorf("an empty list approves nothing and still shows what runs: %+v", v)
	}
}

func TestParseListRefusesWhatCouldApproveTooMuch(t *testing.T) {
	good, _ := json.Marshal(List{Releases: []Release{release("v1", "1")}})
	if l, err := ParseList(good); err != nil || len(l.Releases) != 1 {
		t.Fatalf("a good list: %v", err)
	}
	if _, err := ParseList([]byte(`{"releases":[]}`)); err != nil {
		t.Fatalf("a list that approves nothing yet: %v", err)
	}
	for name, change := range map[string]func(string) string{
		"empty file":            func(string) string { return "" },
		"no releases":           func(string) string { return "{}" },
		"text behind":           func(s string) string { return s + "{}" },
		"unknown field":         func(s string) string { return strings.Replace(s, `"free_files"`, `"free"`, 1) },
		"no name":               func(s string) string { return strings.Replace(s, `"name":"v1"`, `"name":""`, 1) },
		"short compose hash":    func(s string) string { return strings.Replace(s, hash("1"), hash("1")[1:], 1) },
		"uppercase hash":        func(s string) string { return strings.Replace(s, hash("c"), hash("C"), 1) },
		"an image by tag":       func(s string) string { return strings.Replace(s, image("1"), "sandbox:latest", 1) },
		"no image":              func(s string) string { return strings.Replace(s, `"images":{`, `"images":{},"x":{`, 1) },
		"a file fixed and free": func(s string) string { return strings.Replace(s, `".env"`, `"config.yaml"`, 1) },
	} {
		if _, err := ParseList([]byte(change(string(good)))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

const (
	scanApp  = "0g-agentic-id-sandbox-provider-dev"
	scanNode = "0x8d8ad3993a75e2f7b7cb35483e62213a19a119f0"
)

type scanStub struct {
	*httptest.Server
	asked  []string
	answer func(op string) (int, []byte)
}

func newScanStub(t *testing.T, prefix string) *scanStub {
	t.Helper()
	st := &scanStub{answer: func(op string) (int, []byte) {
		raw, err := os.ReadFile("testdata/" + op + ".json")
		if err != nil {
			t.Error(err)
		}
		return http.StatusOK, raw
	}}
	st.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		st.asked = append(st.asked, r.URL.Path+" "+q.Get("operation")+" "+q.Get("scope")+" "+q.Get("signer")+" "+q.Get("limit"))
		if r.URL.Path != prefix+"/api/apps/"+scanApp+"/events" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status, raw := st.answer(q.Get("operation"))
		w.WriteHeader(status)
		w.Write(raw)
	}))
	t.Cleanup(st.Close)
	return st
}

func (st *scanStub) pin() string {
	sum := sha256.Sum256(st.Certificate().RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func (st *scanStub) running() (Running, error) {
	return (&Scan{}).Running(context.Background(), st.URL, st.pin(), scanApp, []string{scanNode})
}

// The two answers in testdata are what the testnet scan said about a real node on 2026-12-23.
func TestScanReadsARealNode(t *testing.T) {
	for _, prefix := range []string{"", "/testnet", "/testnet/", "/api"} {
		path := strings.TrimSuffix(strings.TrimSuffix(prefix, "/"), "/api")
		st := newScanStub(t, path)
		r, err := (&Scan{}).Running(context.Background(), st.URL+prefix, "0x"+st.pin(), scanApp, []string{scanNode})
		if err != nil {
			t.Fatalf("%q: %v", prefix, err)
		}
		if len(st.asked) != 2 || st.asked[0] != path+"/api/apps/"+scanApp+"/events start_app all "+scanNode+" 1000" || !strings.Contains(st.asked[1], " start_service all ") {
			t.Fatalf("%q: asked %q", prefix, st.asked)
		}
		if got := r.OtherApps(); !slices.Equal(got, []string{"0g-agentic-id-dev", "0g-sandbox-account-broker-dev", "claude-disk-probe"}) {
			t.Fatalf("other apps %v", got)
		}
		if len(r.Nodes) != 1 || len(r.Nodes[0].Starts) != 4 {
			t.Fatalf("five starts of four codes: %d nodes, %d codes", len(r.Nodes), len(r.Nodes[0].Starts))
		}
		list := &List{}
		for i, s := range r.Nodes[0].Starts {
			rel := Release{Name: fmt.Sprintf("r%d", i), ComposeHash: s.ComposeHash, Images: s.Images, Files: clone(s.Files), FreeFiles: []string{".env"}}
			delete(rel.Files, ".env")
			list.Releases = append(list.Releases, rel)
		}
		raw, _ := json.Marshal(list)
		if list, err = ParseList(raw); err != nil {
			t.Fatal(err)
		}
		if v := list.Judge(r); !v.Approved || v.Name != "r3" || v.Newest[0].At != 1797940894 {
			t.Fatalf("all four approved: %v %q %q", v.Approved, v.Name, v.Why)
		}
		list.Releases = list.Releases[1:]
		if v := list.Judge(r); v.Approved {
			t.Fatal("the first code this node ran is not on the list any more")
		}
	}
}

func TestScanAnswersThatCannotBeUsed(t *testing.T) {
	edit := func(change func(top, node map[string]any)) func(string) (int, []byte) {
		return func(op string) (int, []byte) {
			raw, _ := os.ReadFile("testdata/" + op + ".json")
			var top map[string]any
			json.Unmarshal(raw, &top)
			change(top, top["nodes"].([]any)[0].(map[string]any))
			raw, _ = json.Marshal(top)
			return http.StatusOK, raw
		}
	}
	for name, answer := range map[string]func(string) (int, []byte){
		"an error":            func(string) (int, []byte) { return http.StatusBadGateway, nil },
		"unknown to the scan": func(string) (int, []byte) { return http.StatusNotFound, nil },
		"no json":             func(string) (int, []byte) { return http.StatusOK, []byte("<html>") },
		"too long":            func(string) (int, []byte) { return http.StatusOK, make([]byte, scanAnswerLimit+1) },
		"another app":         edit(func(top, _ map[string]any) { top["app_id"] = "other" }),
		"another node":        edit(func(_, n map[string]any) { n["signer"] = "0x01" }),
		"two nodes":           edit(func(top, n map[string]any) { top["nodes"] = []any{n, n} }),
		"no node":             edit(func(top, _ map[string]any) { top["nodes"] = []any{} }),
		"not verified":        edit(func(_, n map[string]any) { n["error"] = "quote refused" }),
		"an old observation":  edit(func(top, n map[string]any) { n["checked_at"] = top["now"].(float64) - 901 }),
		"never checked":       edit(func(_, n map[string]any) { n["checked_at"] = 0 }),
		"starts left out":     edit(func(_, n map[string]any) { n["in_scope"] = n["in_scope"].(float64) + 1 }),
		"fewer than it says":  edit(func(_, n map[string]any) { n["events"] = []any{}; n["in_scope"], n["returned"] = 3, 3 }),
		"another operation": edit(func(_, n map[string]any) {
			n["events"] = []any{map[string]any{"operation": "stop_app", "digest_matches": true, "payload": map[string]any{"app_id": scanApp}}}
			n["in_scope"], n["returned"] = 1, 1
		}),
	} {
		st := newScanStub(t, "")
		st.answer = answer
		if _, err := st.running(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	st := newScanStub(t, "")
	if _, err := (&Scan{}).Running(context.Background(), st.URL, strings.Repeat("ab", 32), scanApp, []string{scanNode}); err == nil {
		t.Error("another key than the pinned one: accepted")
	}
	if len(st.asked) != 0 {
		t.Error("a request reached a scan with the wrong key")
	}
	for _, bad := range []string{"http://scan.example", "https://user:pw@scan.example", "https://scan.example?x=1", "", "scan.example"} {
		if _, err := (&Scan{}).Running(context.Background(), bad, st.pin(), scanApp, []string{scanNode}); err == nil {
			t.Errorf("address %q: accepted", bad)
		}
	}
	if _, err := (&Scan{}).Running(context.Background(), st.URL, "", scanApp, []string{scanNode}); err == nil {
		t.Error("no pin: accepted")
	}
	if _, err := (&Scan{}).Running(context.Background(), st.URL, st.pin(), scanApp, nil); err == nil {
		t.Error("no node: accepted")
	}
}

func TestScanEventsThatAreNotProven(t *testing.T) {
	good := map[string]any{"app_id": scanApp, "result": "success", "timestamp": 9, "compose_hash": hash("2"),
		"image_hash": map[string]any{"sandbox": image("2"), "db": image("0")}, "volumes_hash": map[string]any{"config.yaml": hash("c")}}
	changed := func(key string, v any) map[string]any {
		p := map[string]any{}
		for k, v := range good {
			p[k] = v
		}
		p[key] = v
		return p
	}
	list := &List{Releases: []Release{release("v2", "2")}}
	for name, c := range map[string]struct {
		payload  any
		proven   any
		approved bool
	}{
		"good":                       {good, true, true},
		"the digest does not match":  {good, false, false},
		"the digest was not checked": {good, nil, false},
		"no payload":                 {nil, true, false},
		"a text":                     {"start", true, false},
		"no app id":                  {changed("app_id", ""), true, false},
		"no time":                    {changed("timestamp", nil), true, false},
		"files in the old format":    {changed("volumes_hash", "abc"), true, false},
		"another app":                {changed("app_id", "other"), true, true},
		"another app's, not proven":  {changed("app_id", "other"), false, false},
	} {
		st := newScanStub(t, "")
		st.answer = func(op string) (int, []byte) {
			events := []any{}
			if op == "start_app" {
				events = append(events, map[string]any{"operation": op, "digest_matches": true, "payload": good},
					map[string]any{"operation": op, "digest_matches": c.proven, "payload": c.payload})
			}
			raw, _ := json.Marshal(map[string]any{"app_id": scanApp, "now": 1000, "nodes": []any{map[string]any{
				"signer": scanNode, "checked_at": 990, "error": nil, "in_scope": len(events), "returned": len(events), "events": events}}})
			return http.StatusOK, raw
		}
		r, err := st.running()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if v := list.Judge(r); v.Approved != c.approved {
			t.Errorf("%s: approved %v (%s)", name, v.Approved, v.Why)
		}
	}
}

func TestScanStartServiceCounts(t *testing.T) {
	st := newScanStub(t, "")
	real := st.answer
	st.answer = func(op string) (int, []byte) {
		status, raw := real("start_app")
		if op == "start_service" {
			raw = []byte(strings.ReplaceAll(strings.ReplaceAll(string(raw), `"operation": "start_app"`, `"operation": "start_service"`), "ca08ffe01a2b", "ba08ffe01a2b"))
		}
		return status, raw
	}
	r, err := st.running()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Nodes[0].Starts) != 5 {
		t.Fatalf("a service started with other code is a start of its own: %d", len(r.Nodes[0].Starts))
	}
}

func TestScanGivesUpInTime(t *testing.T) {
	st := newScanStub(t, "")
	hold := make(chan struct{})
	st.answer = func(string) (int, []byte) { <-hold; return http.StatusOK, nil }
	defer close(hold)
	began := time.Now()
	if _, err := (&Scan{PerCall: 50 * time.Millisecond}).Running(context.Background(), st.URL, st.pin(), scanApp, []string{scanNode}); err == nil || time.Since(began) > 5*time.Second {
		t.Fatalf("after %s: %v", time.Since(began), err)
	}
}

func TestAReadingHasALimit(t *testing.T) {
	st := newScanStub(t, "")
	r, err := st.running()
	if err != nil {
		t.Fatal(err)
	}
	if n := r.size(); n < 2000 || n > readingLimit/10 {
		t.Fatalf("a real reading has %d bytes, the limit is %d", n, readingLimit)
	}
	real := st.answer
	files := func(n, length int) {
		st.answer = func(op string) (int, []byte) {
			if op != "start_app" {
				return real(op)
			}
			named := map[string]string{}
			for i := range n {
				named[fmt.Sprintf("%0*d", length, i)] = "sha384:"
			}
			return http.StatusOK, answerWith(t, map[string]any{"app_id": scanApp, "result": "success", "timestamp": 1, "volumes_hash": named})
		}
	}
	files(150, 1500)
	if _, err := st.running(); err != nil {
		t.Fatalf("150 names of 1500 letters: %v", err)
	}
	for _, long := range [][2]int{{200, 1500}, {20000, 5}} {
		files(long[0], long[1])
		if _, err := st.running(); !errors.Is(err, ErrTooMuch) {
			t.Fatalf("%d names of %d letters: %v", long[0], long[1], err)
		}
	}
	st.answer = real
	defer func(was int) { readingLimit = was }(readingLimit)
	readingLimit = r.size()
	if _, err := st.running(); err != nil {
		t.Fatalf("just the limit: %v", err)
	}
	readingLimit--
	if _, err := st.running(); !errors.Is(err, ErrTooMuch) {
		t.Fatalf("one byte more than the limit: %v", err)
	}
}

func answerWith(t *testing.T, payload map[string]any) []byte {
	now := time.Now().Unix()
	raw, err := json.Marshal(map[string]any{"app_id": scanApp, "now": now, "nodes": []map[string]any{{
		"signer": scanNode, "checked_at": now, "in_scope": 1, "returned": 1,
		"events": []map[string]any{{"operation": "start_app", "digest_matches": true, "payload": payload}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
