// Package simchain is a chain inside a test: go-ethereum's simulated one, with
// TappRegistry and SandboxServing on it behind their beacon proxies, set up as
// on a real network. It answers JSON-RPC over HTTP, so that chain.Client works
// against it as it does against a node.
//
// The contracts' code lies next to this file. That of this repository is
// written by `make build-contracts`; TappRegistry.bin is version 0.2.0 of
// contract/src/TappRegistry.sol in 0g-tapp (e0fc4c2, v0.11.1).
package simchain

import (
	"context"
	"crypto/ecdsa"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/node"

	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/0gfoundation/0g-sandbox/internal/config"
)

const (
	// ID is the chain id of every simulated chain.
	ID = 1337
	// AppID is the app that the chain begins with.
	AppID = "sandbox-provider"
	// URL is the address its service is registered with.
	URL = "https://provider.example"
)

// Prices and fee of the registered service, in neuron per minute and per create.
var (
	PricePerCPUPerMin   = big.NewInt(60_000)
	PricePerMemGBPerMin = big.NewInt(30_000)
	CreateFee           = big.NewInt(1_000)
)

//go:embed *.bin
var code embed.FS

type Chain struct {
	RPC        string
	Eth        *ethclient.Client
	Registry   *chain.TappRegistry
	Settlement *chain.SandboxServing

	RegistryAddress, SettlementAddress common.Address

	Owner *ecdsa.PrivateKey // of the app and of both beacons
	Node  *ecdsa.PrivateKey // the app's node, which is the provider

	t testing.TB
}

// New sets a chain up: both contracts, the app with one node, and the node's
// service. It ends with the test.
func New(t testing.TB) *Chain {
	t.Helper()
	c := &Chain{Owner: key(t), Node: key(t), t: t}
	port := freePort(t)
	backend := simulated.NewBackend(
		types.GenesisAlloc{crypto.PubkeyToAddress(c.Owner.PublicKey): {Balance: new(big.Int).Lsh(big.NewInt(1), 100)}},
		simulated.WithBlockGasLimit(30_000_000),
		func(conf *node.Config, _ *ethconfig.Config) {
			conf.HTTPHost, conf.HTTPPort, conf.HTTPModules = "127.0.0.1", port, []string{"eth", "net", "txpool"}
		})
	c.RPC = fmt.Sprintf("http://127.0.0.1:%d", port)
	var err error
	if c.Eth, err = ethclient.Dial(c.RPC); err != nil {
		t.Fatalf("dial the simulated chain: %v", err)
	}
	backend.Commit() // the first block does not know the newer opcodes yet
	stop := mine(backend, c.Eth)
	t.Cleanup(func() { stop(); c.Eth.Close(); _ = backend.Close() })

	c.RegistryAddress = c.behindProxy("TappRegistry", chain.TappRegistryMetaData.ABI, big.NewInt(0), big.NewInt(0))
	c.SettlementAddress = c.behindProxy("SandboxServing", chain.SandboxServingMetaData.ABI, c.RegistryAddress)
	if c.Registry, err = chain.NewTappRegistry(c.RegistryAddress, c.Eth); err != nil {
		t.Fatal(err)
	}
	if c.Settlement, err = chain.NewSandboxServing(c.SettlementAddress, c.Eth); err != nil {
		t.Fatal(err)
	}

	c.Fund(c.Node)
	provider := crypto.PubkeyToAddress(c.Node.PublicKey)
	c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		return c.Registry.RegisterApp(o, AppID, []byte("compose"), []byte("volumes"), [][]byte{[]byte("image")}, provider, "https://node.example")
	})
	c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		return c.Registry.AuthorizeInvalidator(o, AppID, c.SettlementAddress)
	})
	c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		return c.Settlement.AddOrUpdateService(o, provider, URL, AppID, PricePerCPUPerMin, CreateFee, PricePerMemGBPerMin)
	})
	return c
}

// Provider is the address the chain's service is registered under.
func (c *Chain) Provider() common.Address { return crypto.PubkeyToAddress(c.Node.PublicKey) }

// Config is the part of a provider's settings that says where the chain is.
func (c *Chain) Config() config.ChainConfig {
	return config.ChainConfig{
		RPCURL: c.RPC, ChainID: ID,
		ContractAddress: c.SettlementAddress.Hex(), TappRegistry: c.RegistryAddress.Hex(),
		TEEPrivateKey: hex.EncodeToString(crypto.FromECDSA(c.Node)),
	}
}

// Client is the provider's client of this chain.
func (c *Chain) Client() *chain.Client {
	c.t.Helper()
	client, err := chain.NewClient(&config.Config{Chain: c.Config()})
	if err != nil {
		c.t.Fatalf("chain client: %v", err)
	}
	return client
}

// Wallet is a new wallet with money for gas.
func (c *Chain) Wallet() *ecdsa.PrivateKey {
	c.t.Helper()
	k := key(c.t)
	c.Fund(k)
	return k
}

func (c *Chain) Fund(k *ecdsa.PrivateKey) {
	c.t.Helper()
	to := crypto.PubkeyToAddress(k.PublicKey)
	c.Do(c.Owner, new(big.Int).Lsh(big.NewInt(1), 70), func(o *bind.TransactOpts) (*types.Transaction, error) {
		o.GasLimit = 21_000
		return bind.NewBoundContract(to, abi.ABI{}, c.Eth, c.Eth, c.Eth).Transfer(o)
	})
}

// Deposit puts neuron of the wallet's own aside for the provider.
func (c *Chain) Deposit(k *ecdsa.PrivateKey, neuron int64) {
	c.t.Helper()
	c.Do(k, big.NewInt(neuron), func(o *bind.TransactOpts) (*types.Transaction, error) {
		return c.Settlement.Deposit(o, o.From, c.Provider())
	})
}

// Acknowledge accepts the app as it is now.
func (c *Chain) Acknowledge(k *ecdsa.PrivateKey) {
	c.t.Helper()
	c.Do(k, nil, func(o *bind.TransactOpts) (*types.Transaction, error) { return c.Registry.AcknowledgeApp(o, AppID) })
}

// Do sends what `send` makes, signed by k and with value, and waits until it is
// in a block. A transaction that fails ends the test.
func (c *Chain) Do(k *ecdsa.PrivateKey, value *big.Int, send func(*bind.TransactOpts) (*types.Transaction, error)) *types.Receipt {
	c.t.Helper()
	opts, err := bind.NewKeyedTransactorWithChainID(k, big.NewInt(ID))
	if err != nil {
		c.t.Fatal(err)
	}
	opts.Value = value
	tx, err := send(opts)
	if err != nil {
		c.t.Fatalf("send: %v", err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(3 * time.Millisecond) {
		r, err := c.Eth.TransactionReceipt(context.Background(), tx.Hash())
		switch {
		case err == nil && r.Status == types.ReceiptStatusSuccessful:
			return r
		case err == nil:
			c.t.Fatalf("transaction %s failed", tx.Hash())
		case !errors.Is(err, ethereum.NotFound) || time.Now().After(end):
			c.t.Fatalf("receipt of %s: %v", tx.Hash(), err)
		}
	}
}

// behindProxy makes a contract the way cmd/deploy does: the code, a beacon that
// names it, and the proxy that is its address.
func (c *Chain) behindProxy(name, abiJSON string, initialize ...any) common.Address {
	c.t.Helper()
	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		c.t.Fatal(err)
	}
	call, err := parsed.Pack("initialize", initialize...)
	if err != nil {
		c.t.Fatalf("initialize %s: %v", name, err)
	}
	impl := c.create(name, "")
	beacon := c.create("UpgradeableBeacon", `[{"type":"constructor","inputs":[{"name":"impl","type":"address"},{"name":"owner","type":"address"}]}]`,
		impl, crypto.PubkeyToAddress(c.Owner.PublicKey))
	return c.create("BeaconProxy", `[{"type":"constructor","inputs":[{"name":"beacon","type":"address"},{"name":"data","type":"bytes"}],"stateMutability":"payable"}]`, beacon, call)
}

func (c *Chain) create(name, constructor string, params ...any) common.Address {
	c.t.Helper()
	raw, err := code.ReadFile(name + ".bin")
	if err != nil {
		c.t.Fatal(err)
	}
	bin, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		c.t.Fatalf("code of %s: %v", name, err)
	}
	var parsed abi.ABI
	if constructor != "" {
		if parsed, err = abi.JSON(strings.NewReader(constructor)); err != nil {
			c.t.Fatal(err)
		}
	}
	return c.Do(c.Owner, nil, func(o *bind.TransactOpts) (*types.Transaction, error) {
		_, tx, _, err := bind.DeployContract(o, parsed, bin, c.Eth, params...)
		return tx, err
	}).ContractAddress
}

// mine puts whatever waits into a block, until it is stopped.
func mine(backend *simulated.Backend, eth *ethclient.Client) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				var pool struct{ Pending hexutil.Uint }
				if err := eth.Client().CallContext(ctx, &pool, "txpool_status"); err == nil && pool.Pending > 0 {
					backend.Commit()
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

func key(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func freePort(t testing.TB) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
