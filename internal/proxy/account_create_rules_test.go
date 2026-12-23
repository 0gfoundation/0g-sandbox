package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestAccountCreateKeepsEveryCreateRule(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		set  func(*Handler)
		want int
	}{
		{"a system port", `{"snapshot":"snap-x","publicPorts":[22222]}`, nil, http.StatusBadRequest},
		{"its own size", `{"snapshot":"snap-x","cpu":64}`, nil, http.StatusBadRequest},
		{"an open sandbox on a sealed-only provider", `{"snapshot":"snap-x"}`, func(h *Handler) { h.SealedOnly = true }, http.StatusBadRequest},
		{"a full disk", `{"snapshot":"snap-x"}`, func(h *Handler) { h.Usage = &fakeUsage{admitErr: errors.New("full")} }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAccountRouteFixture(t, nil)
			if tc.set != nil {
				tc.set(f.h)
			}
			w := f.do(t, http.MethodPost, "/api/sandbox", []byte(tc.body), createPayload("o-1"))
			if w.Code != tc.want {
				t.Fatalf("answered %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if n := len(*f.captured); n != 0 {
				t.Fatalf("the refused create reached Daytona %d times", n)
			}
			if f.mr.Exists("acctorder:o-1") {
				t.Fatal("the refused create still holds its order")
			}
		})
	}
}

func TestAccountSealedCreateNeverReturnsThePrivateKey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scrub bool
	}{{"with the scrub of every upstream answer", true}, {"without it", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSealedAccountFixture(t)
			scrub := f.h.rp.ModifyResponse
			f.h.rp.ModifyResponse = func(resp *http.Response) error {
				var echo map[string]any
				if err := json.Unmarshal((*f.captured)[len(*f.captured)-1], &echo); err != nil {
					return err
				}
				echo["id"], echo["state"], echo["publicPorts"] = "sb-new", "started", []int{8080}
				raw, _ := json.Marshal(echo)
				resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
				resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
				if !tc.scrub {
					return nil
				}
				return scrub(resp)
			}
			w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"sealed","sealed":true}`), createPayload("o-1"))
			if w.Code != http.StatusCreated {
				t.Fatalf("answered %d: %s", w.Code, w.Body.String())
			}
			var sent struct {
				Env map[string]string `json:"env"`
			}
			if err := json.Unmarshal((*f.captured)[len(*f.captured)-1], &sent); err != nil {
				t.Fatal(err)
			}
			key := strings.TrimPrefix(sent.Env["SANDBOX_SEAL_KEY"], "0x")
			if len(key) != 64 {
				t.Fatalf("the container got a key of %d characters", len(key))
			}
			if strings.Contains(w.Body.String(), key) {
				t.Fatal("the answer holds the container's private key")
			}
		})
	}
}
