package main

import (
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/0gfoundation/0g-sandbox/internal/chain"
)

func TestAProviderThatRegisteredTwiceIsListedOnce(t *testing.T) {
	one, two := common.HexToAddress("0x11"), common.HexToAddress("0x22")
	got := providersOf([]chain.ProviderEvent{{Provider: one}, {Provider: two}, {Provider: one}})
	if !slices.Equal(got, []common.Address{one, two}) {
		t.Fatalf("%v", got)
	}
}

func TestTheListOfProviders(t *testing.T) {
	provider := func(last byte) listedProvider {
		return listedProvider{common.BytesToAddress([]byte{last}), "https://p.example", "app-1", big.NewInt(6e16), big.NewInt(1e15), big.NewInt(5e14)}
	}
	show := func(found ...listedProvider) string {
		var out strings.Builder
		printProviders(&out, found)
		return out.String()
	}
	if got := show(); got != "No providers found on-chain.\n" {
		t.Fatalf("%q", got)
	}
	one := show(provider(1))
	for _, want := range []string{
		"Found 1 provider(s) on-chain:", "[1] 0x0000000000000000000000000000000000000001", "URL:         https://p.example", "Create fee:  0.0600 0G",
		"CPU price:   0.000017 0G/CPU/sec  (0.0010 0G/CPU/min)", "Mem price:   0.000008 0G/GB/sec   (0.0005 0G/GB/min)", "AppId:       app-1",
		"export PROVIDER=0x0000000000000000000000000000000000000001\nexport API=https://p.example\n",
	} {
		if !strings.Contains(one, want) {
			t.Errorf("%q is missing in\n%s", want, one)
		}
	}
	if both := show(provider(1), provider(2)); strings.Contains(both, "export") || !strings.Contains(both, "[2] 0x0000000000000000000000000000000000000002") {
		t.Fatalf("a choice among several is the user's:\n%s", both)
	}
}
