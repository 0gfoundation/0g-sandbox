package main

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

var (
	createWait = 180 * time.Second
	otherWait  = 90 * time.Second
)

func tlsPinList(spec string) []string {
	var pins []string
	for _, p := range strings.Split(spec, ",") {
		if p = strings.TrimSpace(p); p != "" {
			pins = append(pins, p)
		}
	}
	return pins
}

func addAPIFlags(fs *flag.FlagSet) (*string, *string) {
	apiURL := fs.String("api", "http://localhost:8080", "0G sandbox API URL (a provider or an account broker)")
	tlsPin := fs.String("tls-pin", envOrDefault("USER_TLS_PIN", ""),
		"SHA-256 of the server's TLS public key (hex, with or without 0x, several separated by commas); or set USER_TLS_PIN")
	return apiURL, tlsPin
}

func userHTTPClient(tlsPin string, wait time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if pins := tlsPinList(tlsPin); len(pins) > 0 {
		cfg, err := appauth.PinnedTLSConfig(pins)
		if err != nil {
			fatalf("--tls-pin: %v", err)
		}
		transport.TLSClientConfig = cfg
	}
	return &http.Client{Timeout: wait, Transport: transport}
}

func sendFailure(action string, err error) string {
	if errors.Is(err, appauth.ErrTLSPinMismatch) {
		return "the server's TLS key is not the pinned one"
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return "the certificate of this server is signed by no public authority; use --tls-pin (or USER_TLS_PIN) to name its key: the SHA-256 of the TLS key of the broker's app id, from the scan"
	}
	return fmt.Sprintf("%s: %v", action, err)
}

func sendRequest(client *http.Client, req *http.Request, action string) *http.Response {
	resp, err := client.Do(req)
	if err != nil {
		fatalf("%s", sendFailure(action, err))
	}
	return resp
}

func readBody(action string, resp *http.Response) []byte {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		fatalf("%s", statusFailure(action, resp.StatusCode, body))
	}
	if err != nil {
		fatalf("%s: the answer broke off after %d bytes: %v", action, len(body), err)
	}
	return body
}

// providerAddressFor resolves (and caches) the destination provider's on-chain
// address from GET /api/info, to bind signed requests to that provider —
// without the binding a captured signature replays at any other provider.
// Returns "" if the lookup fails; the server accepts unbound messages while
// AUTH_STRICT is off, so a flaky info endpoint degrades rather than bricks.
var providerAddrCache = map[string]string{}

func providerAddressFor(client *http.Client, apiBase string) string {
	if v, ok := providerAddrCache[apiBase]; ok {
		return v
	}
	addr := ""
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(apiBase, "/")+"/api/info", nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		var info struct {
			ProviderAddress string `json:"provider_address"`
		}
		if json.NewDecoder(resp.Body).Decode(&info) == nil {
			addr = info.ProviderAddress
		}
	}
	if addr == "" {
		fmt.Fprintln(os.Stderr, "warn: could not resolve provider_address from /api/info; signing without provider binding")
	}
	providerAddrCache[apiBase] = addr
	return addr
}

func execWait(timeoutSecs int) time.Duration {
	return max(otherWait, time.Duration(timeoutSecs)*time.Second+30*time.Second)
}
