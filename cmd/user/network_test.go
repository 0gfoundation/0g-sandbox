package main

import (
	"context"
	"errors"
	"flag"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

type chainOf int64

func (c chainOf) ChainID(context.Context) (*big.Int, error) {
	if c == 0 {
		return nil, errors.New("no answer")
	}
	return big.NewInt(int64(c)), nil
}

type registryOf common.Address

func (r registryOf) TappRegistry(*bind.CallOpts) (common.Address, error) {
	if common.Address(r) == (common.Address{}) {
		return common.Address{}, errors.New("no answer")
	}
	return common.Address(r), nil
}

func TestTheNetworkIsTheOneTheEndpointSpeaksFor(t *testing.T) {
	t.Setenv("TAPP_REGISTRY", "")
	flags := func(args ...string) *chainFlags {
		fs := flag.NewFlagSet("deposit", flag.ContinueOnError)
		cf := addChainFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return cf
	}
	named, other := common.HexToAddress("0x54874F536301c993922Dd95097e3902e7FBfe612"), "0x2Ce80374318B1d7Fb3345724457a182E0ad165c9"

	if id, err := flags().networkID(context.Background(), chainOf(16661)); err != nil || id.Int64() != 16661 {
		t.Fatalf("without --chain-id the endpoint's own chain is meant, got %v, %v", id, err)
	}
	if id, err := flags("--chain-id", "1337").networkID(context.Background(), chainOf(16661)); err != nil || id.Int64() != 1337 {
		t.Fatalf("--chain-id is taken as it is, got %v, %v", id, err)
	}
	if _, err := flags().networkID(context.Background(), chainOf(0)); err == nil {
		t.Fatal("an endpoint that does not say its chain ends the command")
	}

	if a, err := flags().registry(nil, registryOf(named)); err != nil || a != named {
		t.Fatalf("without --tapp the settlement contract's own registry is meant, got %v, %v", a, err)
	}
	if a, err := flags("--tapp", other).registry(nil, registryOf(named)); err != nil || a != common.HexToAddress(other) {
		t.Fatalf("--tapp is taken as it is, got %v, %v", a, err)
	}
	t.Setenv("TAPP_REGISTRY", other)
	if a, err := flags().registry(nil, registryOf(named)); err != nil || a != common.HexToAddress(other) {
		t.Fatalf("TAPP_REGISTRY is taken as it is, got %v, %v", a, err)
	}
	t.Setenv("TAPP_REGISTRY", "")
	if _, err := flags().registry(nil, registryOf(common.Address{})); err == nil {
		t.Fatal("a contract that does not name a registry ends the command")
	}
}
