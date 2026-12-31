package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/0gfoundation/0g-sandbox/test/prodmode/code"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// The stand-in scan has to say what the broker's own reader understands, or the
// production-mode run would test nothing about approved code.
func TestTheStandInScanIsReadByTheBrokersReader(t *testing.T) {
	w := &world{apps: map[string]*app{"prov-app": newApp("prov-app", 1)}, scanTLS: newApp("scan", 0), owners: map[string]common.Address{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /testnet/api/apps/{app}/events", w.serveScan)
	srv := httptest.NewUnstartedServer(mux)
	cert := must(tls.X509KeyPair([]byte(w.scanTLS.certPEM), []byte(w.scanTLS.keyPEM)))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()
	node := strings.ToLower(crypto.PubkeyToAddress(w.apps["prov-app"].node.PublicKey).Hex())
	list := &appcode.List{Releases: []appcode.Release{code.Release("release 1"), code.Release("release 2"), code.Release("release 0")}}
	list.Releases[2].Retired = true
	started := func(op, app, rel, result string, proven bool) {
		w.starts = append(w.starts, measured{op: op, app: app, code: rel, result: result, proven: proven, at: time.Now().Unix()})
	}
	for _, step := range []struct {
		name     string
		do       func()
		approved bool
		release  string
		others   string
	}{
		{"an approved release", func() { w.reboot("release 1") }, true, "release 1", "tapp-monitor"},
		{"another app", func() { started("start_app", "stranger", "x", "success", true) }, true, "release 1", "stranger tapp-monitor"},
		{"other code", func() { started("start_app", "prov-app", "homemade", "success", true) }, false, "", "stranger tapp-monitor"},
		{"a reboot with another release", func() { w.reboot("release 2") }, true, "release 2", "tapp-monitor"},
		{"a service of other code", func() { started("start_service", "prov-app", "homemade", "success", true) }, false, "", "tapp-monitor"},
		{"a retired one", func() { w.reboot("release 0") }, false, "", "tapp-monitor"},
		{"upgraded from it", func() { started("start_app", "prov-app", "release 1", "success", true) }, true, "release 1", "tapp-monitor"},
		{"an unproven start", func() { started("start_app", "prov-app", "release 1", "success", false) }, false, "", "tapp-monitor"},
	} {
		step.do()
		running, err := (&appcode.Scan{}).Running(t.Context(), srv.URL+"/testnet", w.scanTLS.spki, "prov-app", []string{node})
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		v := list.Judge(running)
		if v.Approved != step.approved || (step.approved && v.Name != step.release) || strings.Join(running.OtherApps(), " ") != step.others {
			t.Errorf("%s: approved %v as %q (%s), others %v", step.name, v.Approved, v.Name, v.Why, running.OtherApps())
		}
	}
	w.scanDown = true
	if _, err := (&appcode.Scan{}).Running(t.Context(), srv.URL+"/testnet", w.scanTLS.spki, "prov-app", []string{node}); err == nil {
		t.Error("a scan that is down was read")
	}
}
