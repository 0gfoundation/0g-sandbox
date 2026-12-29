package e2e_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestS48AWalletThatIsNoKeyPaysFromItsUsersAccount(t *testing.T) {
	const account = "acct-wallet"
	e := readyEnv(t)
	wallet, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	address := keyAddr(wallet)
	body := []byte(`{"snapshot":"snap-1"}`)
	if code, out := e.userAs(t, wallet, http.MethodPost, "/api/sandbox", body); code != http.StatusForbidden || out["error"] != "unknown_key" {
		t.Fatalf("a wallet that nobody signs in with: %d %v", code, out)
	}
	e.runFor(15 * time.Second)
	signsIn := map[string]accountfake.WalletEntry{address: {AccountID: account, PrincipalID: "pr-wallet"}}
	e.brok.acc.SetWallets(signsIn)
	minute := e.minuteAt(e.rate)
	e.brok.acc.SetBalance(account, 30*minute)
	theirs := e.balance()

	code, out := e.userAs(t, wallet, http.MethodPost, "/api/sandbox", body)
	id, _ := out["id"].(string)
	if code != http.StatusOK || id == "" {
		t.Fatalf("the wallet's create: %d %v", code, out)
	}
	keyID := "wallet:" + account + ":" + address
	if o := e.orderIn(t, account, id); o.AccountID != account || o.PrincipalID != "pr-wallet" || o.KeyID != keyID || o.KeyAddress != address {
		t.Errorf("the order is of %s/%s/%s at %s", o.AccountID, o.PrincipalID, o.KeyID, o.KeyAddress)
	}
	labels := e.daytonaF.labels(id)
	for k, want := range map[string]string{"daytona-owner": "acct:" + account, "0g-billing": "account", "0g-principal": "pr-wallet", "0g-key": keyID} {
		if labels[k] != want {
			t.Errorf("label %s is %q, want %q", k, labels[k], want)
		}
	}
	e.runFor(2 * time.Minute)

	billedOver := func(d time.Duration) int64 {
		before := e.brok.acc.Balance(account)
		e.runFor(d)
		return before - e.brok.acc.Balance(account)
	}
	if got, want := billedOver(3*time.Minute), 3*minute; got != want {
		t.Errorf("three minutes billed %d, want %d", got, want)
	}
	e.brok.acc.SetWallets(nil)
	if got, want := billedOver(12*time.Minute), 12*minute; got != want {
		t.Errorf("twelve minutes without a word about wallets billed %d, want %d", got, want)
	}
	if st, v := e.daytonaF.state(id), e.lastAnswer(t, id); st != "started" || v != "continue" {
		t.Errorf("after them: state %s, verdict %s", st, v)
	}
	if code, out := e.userAs(t, wallet, http.MethodGet, "/api/sandbox/"+id, nil); code != http.StatusOK {
		t.Errorf("the wallet looks at its sandbox meanwhile: %d %v", code, out)
	}
	e.brok.acc.SetWallets(signsIn)
	for i := 0; i < 64 && e.daytonaF.state(id) == "started"; i++ {
		e.runFor(15 * time.Second)
	}
	if st := e.daytonaF.state(id); st != "stopped" {
		t.Errorf("with its money used up the sandbox is %s, want stopped", st)
	}
	if left := e.brok.acc.Balance(account); left > 0 || left < -3*minute {
		t.Errorf("%d are left when it stopped, want at most three minutes too much, as with a key", left)
	}
	if e.balance() != theirs {
		t.Errorf("another account paid %d", theirs-e.balance())
	}

	e.brok.acc.SetBalance(account, 1000*minute)
	if code, out := e.userAs(t, wallet, http.MethodPost, "/api/sandbox/"+id+"/start", nil); code != http.StatusOK {
		t.Fatalf("a start with new money: %d %v", code, out)
	}
	e.runFor(time.Minute)
	e.brok.acc.SetWallets(map[string]accountfake.WalletEntry{})
	e.runFor(7 * time.Minute)
	if st := e.daytonaF.state(id); st != "stopped" {
		t.Errorf("seven minutes after its user gave the wallet up the sandbox is %s, want stopped", st)
	}
}
