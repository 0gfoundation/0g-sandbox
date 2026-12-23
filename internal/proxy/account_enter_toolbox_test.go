package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func (f *enterFixture) appDoP(t *testing.T, method, signPath, requestPath string, body []byte, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	payloadJSON, _ := json.Marshal(payload)
	hdr, err := appauth.Sign(f.appKey, "broker", "provider-app", method, signPath, body, payloadJSON, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	var req *http.Request
	if body == nil {
		req = httptest.NewRequest(method, requestPath, nil)
	} else {
		req = httptest.NewRequest(method, requestPath, strings.NewReader(string(body)))
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	f.r.ServeHTTP(w, req)
	return w
}

func toolboxSealedSeen(blocks bool, id string) []string {
	if blocks {
		return []string{"GET /api/sandbox/" + id}
	}
	return []string{"GET /api/sandbox/" + id, "POST /api/toolbox/" + id + "/x"}
}

func accountEnterSandbox(id string) daytona.Sandbox {
	return daytona.Sandbox{ID: id, State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-1", rateLabel: "1000:2000:3000"}}
}

func TestAccountEnter_ToolboxBothRoutes(t *testing.T) {
	f := newEnterFixture(t, func(walletOwner string) []daytona.Sandbox {
		return []daytona.Sandbox{
			accountEnterSandbox("sb-a"),
			{ID: "sb-other", State: "started", Labels: map[string]string{
				ownerLabel: "acct:acc-2", billingLabel: "account", orderLabel: "o-2"}},
			{ID: "sb-wallet", State: "started", Labels: map[string]string{ownerLabel: walletOwner}},
			{ID: "sb-sealed", State: "started", Labels: map[string]string{
				ownerLabel: "acct:acc-1", billingLabel: "account", sealedLabel: "true"}},
			{ID: "sb-sealed-w", State: "started", Labels: map[string]string{
				ownerLabel: walletOwner, sealedLabel: "true"}},
		}
	})
	blocks := sealBlocksAccess(&daytona.Sandbox{Labels: map[string]string{sealedLabel: "true"}})
	sealedStatus, sealedBodyText := http.StatusForbidden, "sealed sandbox: external access not allowed"
	if !blocks {
		sealedStatus, sealedBodyText = 218, "hello toolbox answer"
	}
	rows := []struct {
		name    string
		caller  string
		method  string
		path    string
		want    int
		bodyHas string
		seen    []string
	}{
		{"app plain", "app", http.MethodPost, "/api/toolbox/sb-a/x?stream=1", 218, "hello toolbox answer",
			[]string{"GET /api/sandbox/sb-a", "POST /api/toolbox/sb-a/x?stream=1"}},
		{"app file read", "app", http.MethodGet, "/api/toolbox/sb-a/file/f.txt", 218, "hello toolbox answer",
			[]string{"GET /api/sandbox/sb-a", "GET /api/toolbox/sb-a/file/f.txt"}},
		{"app other account", "app", http.MethodPost, "/api/toolbox/sb-other/x", http.StatusForbidden, "forbidden",
			[]string{"GET /api/sandbox/sb-other"}},
		{"app unknown", "app", http.MethodPost, "/api/toolbox/sb-none/x", http.StatusNotFound, "sandbox not found",
			[]string{"GET /api/sandbox/sb-none"}},
		{"app sealed", "app", http.MethodPost, "/api/toolbox/sb-sealed/x", sealedStatus, sealedBodyText,
			toolboxSealedSeen(blocks, "sb-sealed")},
		{"wallet plain", "wallet", http.MethodPost, "/api/toolbox/sb-wallet/x", 218, "hello toolbox answer",
			[]string{"GET /api/sandbox/sb-wallet", "POST /api/toolbox/sb-wallet/x"}},
		{"wallet on account sandbox", "wallet", http.MethodPost, "/api/toolbox/sb-a/x", http.StatusForbidden, "forbidden",
			[]string{"GET /api/sandbox/sb-a"}},
		{"wallet sealed", "wallet", http.MethodPost, "/api/toolbox/sb-sealed-w/x", sealedStatus, sealedBodyText,
			toolboxSealedSeen(blocks, "sb-sealed-w")},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f.rt.reset()
			var w *httptest.ResponseRecorder
			if row.caller == "app" {
				w = f.appDoP(t, row.method, row.path, row.path, nil, basePayload())
			} else {
				w = doWalletRequest(t, f.r, f.walletKey, row.method, row.path)
			}
			if w.Code != row.want {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body.String(), row.want)
			}
			if !strings.Contains(w.Body.String(), row.bodyHas) {
				t.Errorf("body %q must contain %q", w.Body.String(), row.bodyHas)
			}
			if row.caller == "app" && row.want == 218 {
				if got := w.Header().Get("X-Toolbox-Marker"); got != "marker-9" {
					t.Errorf("runtime header lost on the way to the caller: %q", got)
				}
			}
			if got := f.rt.requests(); !equalStrings(got, row.seen) {
				t.Errorf("runtime saw %v, want %v", got, row.seen)
			}
		})
	}
}

func TestAccountEnter_ToolboxRuntimeDown(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	f.rt.lookupFail = true
	w := f.appDoP(t, http.MethodPost, "/api/toolbox/sb-a/x", "/api/toolbox/sb-a/x", nil, basePayload())
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "sandbox lookup failed") {
		t.Fatalf("got %d %s, want 503 lookup failed", w.Code, w.Body.String())
	}
	if got := f.rt.requests(); !equalStrings(got, []string{"GET /api/sandbox/sb-a"}) {
		t.Errorf("runtime saw %v, want only the lookup", got)
	}
}

func TestAccountEnter_ToolboxSignatureBoundToQuery(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	w := f.appDoP(t, http.MethodPost, "/api/toolbox/sb-a/x", "/api/toolbox/sb-a/x?stream=1", nil, basePayload())
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "wrong action") {
		t.Fatalf("signature for another query: got %d %s, want 401 wrong action", w.Code, w.Body.String())
	}
	if got := f.rt.requests(); len(got) != 0 {
		t.Errorf("runtime saw %v, want nothing", got)
	}
}

func TestAccountEnter_ToolboxUpgradeRefused(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	for _, upgrade := range []string{"websocket", "h2c"} {
		payloadJSON, _ := json.Marshal(basePayload())
		hdr, err := appauth.Sign(f.appKey, "broker", "provider-app", http.MethodPost, "/api/toolbox/sb-a/x", nil, payloadJSON, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		f.rt.reset()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/toolbox/sb-a/x", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", upgrade)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		f.r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("Upgrade %q: got %d %s, want 403", upgrade, w.Code, w.Body.String())
		}
		if got := f.rt.requests(); !equalStrings(got, []string{"GET /api/sandbox/sb-a"}) {
			t.Errorf("runtime saw %v, want only the lookup", got)
		}
	}
}

func TestAccountEnter_ToolboxAppHeadersNotForwarded(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	w := f.appDoP(t, http.MethodPost, "/api/toolbox/sb-a/x", "/api/toolbox/sb-a/x", nil, basePayload())
	if w.Code != 218 {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	h := f.rt.forwardedHeader()
	for _, name := range []string{"X-App-Id", "X-App-Signed-Message", "X-App-Signature"} {
		if h.Get(name) != "" {
			t.Errorf("%q reached the runtime", name)
		}
	}
	if w := f.appDoP(t, http.MethodPost, "/api/sandbox/sb-a/start", "/api/sandbox/sb-a/start", []byte("{}"), withRatePayload()); w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	h = f.rt.forwardedHeader()
	for _, name := range []string{"X-App-Id", "X-App-Signed-Message", "X-App-Signature"} {
		if h.Get(name) != "" {
			t.Errorf("%q reached the runtime on start", name)
		}
	}
}

func TestAccountEnter_ToolboxWritesNothingToRedis(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	if w := f.appDoP(t, http.MethodPost, "/api/toolbox/sb-a/x", "/api/toolbox/sb-a/x", nil, basePayload()); w.Code != 218 {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	for _, key := range f.mr.Keys() {
		if !strings.HasPrefix(key, "auth:appnonce:") {
			t.Errorf("toolbox wrote Redis key %q", key)
		}
	}
	if lookups := countSandboxLookups(f.rt.requests()); lookups != 1 {
		t.Errorf("one sandbox lookup per request, saw %d", lookups)
	}
}

func TestAccountEnter_ToolboxBodyLimit(t *testing.T) {
	const maxToolbox = 8 << 20
	const maxOther = 1 << 20
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	at := func(n int) []byte {
		return []byte(strings.Repeat("a", n))
	}
	w := f.appDoP(t, http.MethodPost, "/api/toolbox/sb-a/put", "/api/toolbox/sb-a/put", at(maxToolbox), basePayload())
	if w.Code != 218 {
		t.Fatalf("8 MiB toolbox body: got %d %s", w.Code, w.Body.String())
	}
	if n := f.rt.forwardedLength(); n != maxToolbox {
		t.Errorf("runtime received %d bytes, want %d", n, maxToolbox)
	}
	f.rt.reset()
	w = f.appDoP(t, http.MethodPost, "/api/toolbox/sb-a/put", "/api/toolbox/sb-a/put", at(maxToolbox+1), basePayload())
	if w.Code != http.StatusUnauthorized {
		t.Errorf("8 MiB + 1 toolbox body: got %d %s, want 401", w.Code, w.Body.String())
	}
	if got := f.rt.requests(); len(got) != 0 {
		t.Errorf("runtime saw %v, want nothing", got)
	}

	ratePayload := withRatePayload()
	w = f.appDoP(t, http.MethodPost, "/api/sandbox/sb-a/start", "/api/sandbox/sb-a/start", at(maxOther), ratePayload)
	if w.Code != http.StatusOK {
		t.Fatalf("1 MiB body on a non-toolbox route: got %d %s", w.Code, w.Body.String())
	}
	w = f.appDoP(t, http.MethodPost, "/api/sandbox/sb-a/start", "/api/sandbox/sb-a/start", at(maxOther+1), ratePayload)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("1 MiB + 1 body on a non-toolbox route: got %d %s, want 401", w.Code, w.Body.String())
	}
}

func TestAccountEnter_ToolboxBodyStreamsInPieces(t *testing.T) {
	for _, kind := range []string{"text/plain", "application/json"} {
		t.Run(kind, func(t *testing.T) { toolboxStreamsInPieces(t, kind) })
	}
}

func toolboxStreamsInPieces(t *testing.T, contentType string) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	firstSeen := make(chan struct{})
	second := make(chan string, 1)
	f.rt.toolboxFn = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(200)
		w.Write([]byte("part-one;")) //nolint:errcheck
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-firstSeen:
		case <-time.After(10 * time.Second):
			second <- "runtime timed out waiting for the first piece to reach the caller"
			return
		}
		w.Write([]byte("part-two")) //nolint:errcheck
		second <- ""
	}

	proxySrv := httptest.NewServer(f.r)
	defer proxySrv.Close()
	payloadJSON, _ := json.Marshal(basePayload())
	hdr, err := appauth.Sign(f.appKey, "broker", "provider-app", http.MethodGet, "/api/toolbox/sb-a/log", nil, payloadJSON, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/api/toolbox/sb-a/log", nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	head := make([]byte, len("part-one;"))
	if _, err := io.ReadFull(resp.Body, head); err != nil {
		t.Fatalf("the first piece never reached the caller on its own: %v", err)
	}
	close(firstSeen)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(head)+string(rest) != "part-one;part-two" {
		t.Errorf("body %q%s does not match the runtime's answer", head, rest)
	}
	select {
	case msg := <-second:
		if msg != "" {
			t.Fatal(msg)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the runtime never saw the caller finish the first piece")
	}
}

func TestWalletEnter_ParityToolbox(t *testing.T) {
	f := newEnterFixture(t, func(walletOwner string) []daytona.Sandbox {
		return []daytona.Sandbox{{ID: "sb-w", State: "started", Labels: map[string]string{ownerLabel: walletOwner}}}
	})
	w := doSignedWalletBody(t, f.r, f.walletKey, http.MethodPost, "/api/toolbox/sb-w/exec", `{"command":"ls","cwd":"/tmp"}`)
	if w.Code != 218 || w.Body.String() != "hello toolbox answer" {
		t.Errorf("wallet exec answer changed: %d %q", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Toolbox-Marker"); got != "marker-9" {
		t.Errorf("wallet exec lost the runtime's header: %q", got)
	}
	w2 := doWalletRequest(t, f.r, f.walletKey, http.MethodGet, "/api/toolbox/sb-w/file/f.txt")
	if w2.Code != 218 || w2.Body.String() != "hello toolbox answer" {
		t.Errorf("wallet file answer changed: %d %q", w2.Code, w2.Body.String())
	}
	if got := w2.Header().Get("X-Toolbox-Marker"); got != "marker-9" {
		t.Errorf("wallet file read lost the runtime's header: %q", got)
	}
}

func TestAccountEnter_AHangingToolboxTransferStarvesNobody(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox {
		return []daytona.Sandbox{accountEnterSandbox("sb-a"), accountEnterSandbox("sb-b")}
	})
	blocked := make(chan struct{})
	f.rt.toolboxFn = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sb-a/x") {
			<-blocked
			return
		}
		w.Header().Set("X-Toolbox-Marker", "marker-9")
		w.WriteHeader(218)
		w.Write([]byte("hello toolbox answer")) //nolint:errcheck
	}
	go func() {
		f.appDoP(t, http.MethodPost, "/api/toolbox/sb-a/x", "/api/toolbox/sb-a/x", nil, basePayload()) //nolint:errcheck
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		w := f.appDoP(t, http.MethodPost, "/api/toolbox/sb-b/x", "/api/toolbox/sb-b/x", nil, basePayload())
		if w.Code == 218 && w.Body.String() == "hello toolbox answer" && w.Header().Get("X-Toolbox-Marker") == "marker-9" {
			close(blocked)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(blocked)
	t.Fatal("a hanging sandbox transfer starved another request")
}

func TestAccountEnter_TwentyLargeTransfersHoldNoMemory(t *testing.T) {
	f := newEnterFixture(t, func(string) []daytona.Sandbox { return []daytona.Sandbox{accountEnterSandbox("sb-a")} })
	const transfers = 20
	const size = 30 << 20
	chunk := make([]byte, 64<<10)
	f.rt.toolboxFn = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		written := 0
		for written < size {
			n := size - written
			if n > len(chunk) {
				n = len(chunk)
			}
			w.Write(chunk[:n]) //nolint:errcheck
			written += n
		}
	}
	proxySrv := httptest.NewServer(f.r)
	defer proxySrv.Close()
	client := &http.Client{Timeout: 120 * time.Second}
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	stop, peak := make(chan struct{}), make(chan uint64, 1)
	go func() {
		var now runtime.MemStats
		var most uint64
		for {
			runtime.ReadMemStats(&now)
			most = max(most, now.HeapInuse)
			select {
			case <-stop:
				peak <- most
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	var wg sync.WaitGroup
	errs := make(chan error, transfers)
	for i := 0; i < transfers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payloadJSON, _ := json.Marshal(basePayload())
			hdr, err := appauth.Sign(f.appKey, "broker", "provider-app", http.MethodGet, "/api/toolbox/sb-a/download", nil, payloadJSON, time.Now())
			if err != nil {
				errs <- err
				return
			}
			req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/api/toolbox/sb-a/download", nil)
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			resp, err := client.Do(req)
			if err != nil {
				errs <- err
				return
			}
			n, err := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if err == nil && n != size {
				errs <- fmt.Errorf("transfer carried %d bytes, want %d", n, size)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	if most := <-peak; most > before.HeapInuse+100<<20 {
		t.Fatalf("%d transfers of %d bytes at once took %.1f MiB of heap", transfers, size, float64(most-before.HeapInuse)/(1<<20))
	}
}
