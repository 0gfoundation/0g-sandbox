package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// The clients that sign grants have the same file: what they sign is taken here byte for byte.
func TestAGrantAsClientsSignIt(t *testing.T) {
	raw, err := os.ReadFile("testdata/client-grants.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name, Method, Path, Body, MessageB64, Signature string
			ResourceID, Provider, Address                   common.Address
			NowSec                                          int64
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil || len(file.Cases) != 2 {
		t.Fatalf("%d cases, %v", len(file.Cases), err)
	}
	f := newUserFixture(t)
	f.br.SetGranteeApps([]string{"attestor"})
	for _, tc := range file.Cases {
		owner, grantee := strings.ToLower(tc.Address.Hex()), strings.ToLower(tc.ResourceID.Hex())
		f.br.SignerAddress = tc.Provider
		f.br.Now = func() time.Time { return time.Unix(tc.NowSec, 0) }
		f.br.userNonces = newTestNonceStore()
		f.br.Resolver = g2AppResolver{Resolver: f.br.Resolver, app: "attestor", signer: grantee}
		f.accounts.keys[owner] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: owner, Products: []string{"sandbox"}}
		var body []byte
		if tc.Body != "" {
			body = []byte(tc.Body)
		}
		code, resp := g2Call(t, f, tc.Method, tc.Path, body, map[string]string{
			"X-Wallet-Address": tc.Address.Hex(), "X-Signed-Message": tc.MessageB64, "X-Wallet-Signature": tc.Signature,
		})
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.Name, code, resp)
		}
		grants, err := f.store.GrantsOfOwner(context.Background(), owner)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if tc.Method == http.MethodPost {
			want = 1
		}
		if len(grants) != want {
			t.Fatalf("%s: %d grants", tc.Name, len(grants))
		}
		if want == 1 && (len(grants[0].Actions) != 4 || grants[0].ValidUntil != tc.NowSec+90*86400 || grants[0].Grantee != grantee) {
			t.Fatalf("%s: %+v", tc.Name, grants[0])
		}
	}
}
