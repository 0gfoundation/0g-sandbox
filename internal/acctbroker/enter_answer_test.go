package acctbroker

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEnterAnSSHAnswerThatDoesNotFitItselfIsRefused(t *testing.T) {
	f := enterTestFixture(t)
	sbx := enterSandboxAt(t, f, "prov-1")
	path := "/api/sandbox/" + sbx + "/ssh-access"
	for name, answer := range map[string]string{
		"another token in the command": `{"token":"tok","expiresAt":"2030-01-01T00:00:00Z","sshCommand":"ssh other@host.example.com"}`,
		"no token":                     `{"expiresAt":"2030-01-01T00:00:00Z","sshCommand":"ssh tok@host.example.com"}`,
		"no time":                      `{"token":"tok","sshCommand":"ssh tok@host.example.com"}`,
		"a time that is null":          `{"token":"tok","expiresAt":null,"sshCommand":"ssh tok@host.example.com"}`,
		"a time that is none":          `{"token":"tok","expiresAt":"run this instead","sshCommand":"ssh tok@host.example.com"}`,
		"a time that is an object":     `{"token":"tok","expiresAt":{"x":1},"sshCommand":"ssh tok@host.example.com"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f.prov1.sshAnswers.Store([]byte(answer))
			code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
			if code != http.StatusBadGateway || enterCode(t, body) != "provider_answer_invalid" {
				t.Fatalf("%d %s", code, body)
			}
		})
	}
	f.prov1.sshAnswers.Store([]byte(`{"token":"tok","expiresAt":"2030-01-01T00:00:00.000Z","sshCommand":"ssh tok@host.example.com"}`))
	if code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key)); code != http.StatusOK {
		t.Fatalf("the runtime's own spelling of a time: %d %s", code, body)
	}
}

func toolboxAt(t *testing.T, provider http.HandlerFunc) (*userFixture, *httptest.Server, string) {
	t.Helper()
	f := newUserFixture(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/toolbox/", provider)
	own := httptest.NewServer(mux)
	t.Cleanup(own.Close)
	f.srv1.URL = own.URL
	f.addListings()
	srv, _ := enterLive(t, f)
	seedOpenOrder(t, f, "prov-1", "acc-1", "pr-1", f.addr, "sbx-own")
	return f, srv, "/api/toolbox/sbx-own/toolbox/process/execute"
}

func TestToolboxPassesOnWhatKindOfBodyItIs(t *testing.T) {
	got := make(chan http.Header, 1)
	f, srv, path := toolboxAt(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) //nolint:errcheck
		got <- r.Header.Clone()
	})
	for _, kind := range []string{"application/json", `multipart/form-data; boundary="x y"`, ""} {
		req := liveSignedRequest(t, f, http.MethodPost, srv.URL, path, []byte(`{"command":"id"}`), f.key)
		req.Header.Set("Cookie", "a=b")
		req.Header.Set("Authorization", "Bearer mine")
		req.Header.Set("X-Forwarded-For", "192.0.2.7")
		if kind != "" {
			req.Header.Set("Content-Type", kind)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		h := <-got
		if h.Get("Content-Type") != kind {
			t.Errorf("a body of kind %q reached the provider as %q", kind, h.Get("Content-Type"))
		}
		for _, name := range []string{"Cookie", "Authorization", "X-Forwarded-For", "X-Wallet-Address", "X-Signed-Message", "X-Wallet-Signature"} {
			if h.Get(name) != "" {
				t.Errorf("the user's %s reached the provider", name)
			}
		}
	}
}

func TestToolboxPassesOnEachPieceAsItComes(t *testing.T) {
	more := make(chan struct{})
	f, srv, path := toolboxAt(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) //nolint:errcheck
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "first line\n") //nolint:errcheck
		w.(http.Flusher).Flush()
		<-more
		io.WriteString(w, "second line\n") //nolint:errcheck
	})
	resp, err := srv.Client().Do(liveSignedRequest(t, f, http.MethodPost, srv.URL, path, []byte(`{}`), f.key))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewReader(resp.Body)
	first := make(chan string, 1)
	go func() {
		line, _ := lines.ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if line != "first line\n" {
			t.Errorf("first piece %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Error("the first line waits for the second")
	}
	close(more)
	if t.Failed() {
		return
	}
	if rest, err := io.ReadAll(lines); err != nil || string(rest) != "second line\n" {
		t.Errorf("the rest %q, %v", rest, err)
	}
}
