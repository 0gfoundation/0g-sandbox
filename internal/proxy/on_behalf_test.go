package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

// An app that orders for another key and reaches a provider instead of a broker
// would pay for the sandbox itself.
func TestAProviderTakesNoOrderForAnotherKey(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	r, billed := newSeparationEngine(t, nil, key, nil)
	other := "?on_behalf_of=0x" + strings.Repeat("22", 20)
	for _, call := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/sandbox", `{"snapshot":"snap-x"}`},
		{http.MethodGet, "/api/sandbox", ""},
	} {
		w := doSignedWalletBody(t, r, key, call.method, call.path+other, call.body)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"field":"on_behalf_of"`) {
			t.Errorf("%s %s for another key: %d %s", call.method, call.path, w.Code, w.Body)
		}
		if w := doSignedWalletBody(t, r, key, call.method, call.path, call.body); w.Code >= 300 {
			t.Errorf("%s %s for itself: %d %s", call.method, call.path, w.Code, w.Body)
		}
	}
	time.Sleep(50 * time.Millisecond)
	billed.mu.Lock()
	defer billed.mu.Unlock()
	if len(billed.onCreate) != 1 {
		t.Errorf("billed creates: %v, want only the one for itself", billed.onCreate)
	}
}
