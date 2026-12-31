package chain_test

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/0gfoundation/0g-sandbox/internal/chain/simchain"
	"github.com/0gfoundation/0g-sandbox/internal/config"
	"github.com/0gfoundation/0g-sandbox/internal/voucher"
)

func neuron(t *testing.T, what string, got *big.Int, want int64) {
	t.Helper()
	if got == nil || got.Cmp(big.NewInt(want)) != 0 {
		t.Errorf("%s: %v neuron, want %d", what, got, want)
	}
}

// One transaction with a voucher for each thing the contract can say of one.
func TestTheContractJudgesEveryVoucherByItself(t *testing.T) {
	ctx, c := context.Background(), simchain.New(t)
	client, stranger := c.Client(), c.Wallet()
	pays, short, silent := c.Wallet(), c.Wallet(), c.Wallet()
	c.Deposit(pays, 1000)
	c.Deposit(short, 30)
	c.Deposit(silent, 1000)
	c.Acknowledge(pays)
	c.Acknowledge(short)

	made := func(user common.Address, nonce, fee int64) voucher.SandboxVoucher {
		v := voucher.SandboxVoucher{SandboxID: "sb-1", User: user, Provider: c.Provider(), Nonce: big.NewInt(nonce), TotalFee: big.NewInt(fee), UsageHash: voucher.BuildUsageHash("sb-1", 1000, 1060, 60)}
		if err := voucher.Sign(&v, c.Node, big.NewInt(simchain.ID), c.SettlementAddress); err != nil {
			t.Fatal(err)
		}
		return v
	}
	payer, poor, quiet := crypto.PubkeyToAddress(pays.PublicKey), crypto.PubkeyToAddress(short.PublicKey), crypto.PubkeyToAddress(silent.PublicKey)
	forged := made(payer, 9, 5)
	if err := voucher.Sign(&forged, stranger, big.NewInt(simchain.ID), c.SettlementAddress); err != nil {
		t.Fatal(err)
	}
	altered := made(payer, 9, 5)
	altered.TotalFee = big.NewInt(6)

	got, err := client.SettleFeesWithTEE(ctx, []voucher.SandboxVoucher{
		made(payer, 2, 400), made(payer, 1, 400), made(poor, 1, 50), made(quiet, 1, 10), forged, altered, made(payer, 3, 100),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []chain.SettlementStatus{chain.StatusSuccess, chain.StatusInvalidNonce, chain.StatusInsufficientBalance, chain.StatusNotAcknowledged, chain.StatusInvalidSignature, chain.StatusInvalidSignature, chain.StatusSuccess}
	if !slices.Equal(got, want) {
		t.Fatalf("the contract said %v, want %v", got, want)
	}

	balances, err := client.GetBalanceBatch(ctx, []common.Address{payer, poor, quiet}, c.Provider())
	if err != nil {
		t.Fatal(err)
	}
	neuron(t, "who pays has", balances[0], 500)
	neuron(t, "who had too little has", balances[1], 0)
	neuron(t, "who never acknowledged has", balances[2], 1000)
	for user, want := range map[common.Address]int64{payer: 3, poor: 1, quiet: 0} {
		n, err := client.GetLastNonce(ctx, user, c.Provider())
		if err != nil {
			t.Fatal(err)
		}
		neuron(t, "last nonce of "+user.Hex(), n, want)
	}
	earned, err := c.Settlement.GetProviderEarnings(&bind.CallOpts{}, c.Provider())
	if err != nil {
		t.Fatal(err)
	}
	neuron(t, "the provider earned", earned, 400+100+30)

	events, total, _, err := client.GetVoucherEvents(ctx, 0, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	for _, e := range events {
		told = append(told, fmt.Sprint(e.Nonce, e.TotalFee, e.Status))
	}
	if want := []string{"3 100 SUCCESS", "1 50 INSUFFICIENT_BALANCE", "2 400 SUCCESS"}; total != 3 || !slices.Equal(told, want) {
		t.Errorf("the history tells %d: %q, want %q", total, told, want)
	}
}

// A price that is raised asks every user for a new acknowledgement: until then
// nothing more is taken from them.
func TestANewPriceWaitsForTheUsersWord(t *testing.T) {
	ctx, c := context.Background(), simchain.New(t)
	client, k := c.Client(), c.Wallet()
	user := crypto.PubkeyToAddress(k.PublicKey)
	c.Acknowledge(k)
	acked := func(want bool) {
		t.Helper()
		if got, err := client.IsAcknowledged(ctx, user); err != nil || got != want {
			t.Fatalf("acknowledged: %v %v, want %v", got, err, want)
		}
	}
	acked(true)
	c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		return c.Settlement.AddOrUpdateService(o, c.Provider(), simchain.URL, simchain.AppID, big.NewInt(120_000), simchain.CreateFee, simchain.PricePerMemGBPerMin)
	})
	acked(false)
	perCPU, perGB, fee, err := client.GetServicePricing(ctx, c.Provider())
	if err != nil {
		t.Fatal(err)
	}
	neuron(t, "a CPU's second", perCPU, 2000)
	neuron(t, "a GB's second", perGB, 500)
	neuron(t, "a create", fee, 1000)
	c.Acknowledge(k)
	acked(true)
}

// The KMS key is no node of the app: a node's word binds it, and it can settle
// from then on, also when that node is gone.
func TestAKMSProviderIsBoundByAWordOfANode(t *testing.T) {
	ctx, c := context.Background(), simchain.New(t)
	kms := c.Wallet()
	provider := crypto.PubkeyToAddress(kms.PublicKey)
	cfg := c.Config()
	cfg.ProviderPrivateKey = common.Bytes2Hex(crypto.FromECDSA(kms))
	client, err := chain.NewClient(&config.Config{Chain: cfg})
	if err != nil {
		t.Fatal(err)
	}
	active := func(want bool) {
		t.Helper()
		if got, err := client.IsProviderActive(ctx); err != nil || got != want {
			t.Fatalf("the provider may settle: %v %v, want %v", got, err, want)
		}
	}
	active(false)
	word, err := client.KmsProviderEndorsement(simchain.AppID)
	if err != nil {
		t.Fatal(err)
	}
	c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		return c.Settlement.AddOrUpdateKmsService(o, provider, simchain.URL, simchain.AppID, simchain.PricePerCPUPerMin, simchain.CreateFee, simchain.PricePerMemGBPerMin, word)
	})
	active(true)
	addNode, err := abi.JSON(strings.NewReader(`[{"type":"function","name":"addNode","stateMutability":"payable","outputs":[],"inputs":[{"type":"string"},{"type":"address"},{"type":"string"},{"type":"bytes"},{"type":"bytes"}]}]`))
	if err != nil {
		t.Fatal(err)
	}
	c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		return bind.NewBoundContract(c.RegistryAddress, addNode, c.Eth, c.Eth, c.Eth).Transact(o, "addNode", simchain.AppID, o.From, "https://second.example", []byte{}, []byte{})
	})
	c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		return c.Registry.RemoveNode(o, simchain.AppID, c.Provider())
	})
	active(true)

	registered, _, err := chain.ProviderEvents(ctx, c.Eth, c.SettlementAddress, 0)
	if err != nil {
		t.Fatal(err)
	}
	still := map[common.Address]bool{}
	for _, e := range registered {
		if still[e.Provider], err = c.Settlement.IsActiveProvider(&bind.CallOpts{}, e.Provider); err != nil {
			t.Fatal(err)
		}
	}
	if len(still) != 2 || still[c.Provider()] || !still[provider] {
		t.Errorf("registered and active: %v, want the KMS provider alone of two", still)
	}
}
