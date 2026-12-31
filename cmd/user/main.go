// cmd/user — user-side CLI for the 0G sandbox billing system
//
// Chain subcommands (interact with settlement contract directly):
//
//	balance      Show on-chain balance and nonce
//	deposit      Deposit 0G tokens into the contract
//	acknowledge  Acknowledge the TEE signer for a provider
//
// API subcommands (call the billing proxy with EIP-191 signed requests):
//
//	create   Create a new sandbox
//	list     List your sandboxes
//	stop     Stop a running sandbox
//	delete   Delete a sandbox
//
// Private key via --key flag or USER_KEY env var.
//
// Examples:
//
//	# Deposit 0.01 0G for provider
//	go run ./cmd/user/ deposit --provider 0xB831... --amount 0.01
//
//	# Acknowledge TEE signer
//	go run ./cmd/user/ acknowledge --provider 0xB831...
//
//	# Create a sandbox
//	go run ./cmd/user/ create --api http://<provider-host>:8080 --snapshot <name>
//
//	# List sandboxes
//	go run ./cmd/user/ list --api http://<provider-host>:8080
//
//	# Stop a sandbox
//	go run ./cmd/user/ stop --api http://<provider-host>:8080 --id <sandbox-id>
//
//	# Delete a sandbox
//	go run ./cmd/user/ delete --api http://<provider-host>:8080 --id <sandbox-id>
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
)

var version = "dev" // the released one is set by make release-tools

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "balance":
		runBalance(os.Args[2:])
	case "deposit":
		runDeposit(os.Args[2:])
	case "acknowledge":
		runAcknowledge(os.Args[2:])
	case "create":
		runCreate(os.Args[2:])
	case "list":
		runList(os.Args[2:])
	case "stop":
		runStop(os.Args[2:])
	case "delete":
		runDelete(os.Args[2:])
	case "exec":
		runExec(os.Args[2:])
	case "toolbox":
		runToolbox(os.Args[2:])
	case "start":
		runStart(os.Args[2:])
	case "ssh-access":
		runSSHAccess(os.Args[2:])
	case "providers":
		runProviders(os.Args[2:])
	case "listings":
		runListings(os.Args[2:])
	case "account":
		runAccount(os.Args[2:])
	case "snapshots":
		runListSnapshots(os.Args[2:])
	case "grant":
		runGrant(os.Args[2:])
	case "grants":
		runGrants(os.Args[2:])
	case "revoke-grant":
		runRevokeGrant(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "usage: user <subcommand> [flags]")
	fmt.Fprintln(os.Stderr, "  chain:  balance | deposit | acknowledge")
	fmt.Fprintln(os.Stderr, "  api:    providers | listings | create | list | start | stop | delete | exec | toolbox | ssh-access | snapshots | account | grant | grants | revoke-grant")
	fmt.Fprintln(os.Stderr, "  other:  version")
}

// ── Shared chain flags ───────────────────────────────────────────────────────

type chainFlags struct {
	rpc      string
	chainID  int64
	contract string
	tapp     string
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func addChainFlags(fs *flag.FlagSet) *chainFlags {
	cf := &chainFlags{}
	fs.StringVar(&cf.rpc, "rpc", envOrDefault("RPC_URL", "https://evmrpc-testnet.0g.ai"), "RPC endpoint")
	fs.Int64Var(&cf.chainID, "chain-id", 0, "Chain ID (default: the one the RPC endpoint names)")
	fs.StringVar(&cf.contract, "contract", envOrDefault("SETTLEMENT_CONTRACT", ""), "Settlement contract address (required: set --contract or SETTLEMENT_CONTRACT env)")
	fs.StringVar(&cf.tapp, "tapp", envOrDefault("TAPP_REGISTRY", ""), "TappRegistry contract address (default: the one the settlement contract names)")
	return cf
}

func (cf *chainFlags) networkID(ctx context.Context, eth interface {
	ChainID(context.Context) (*big.Int, error)
}) (*big.Int, error) {
	if cf.chainID != 0 {
		return big.NewInt(cf.chainID), nil
	}
	return eth.ChainID(ctx)
}

// registry is where an acknowledgement counts: the settlement contract asks no other.
func (cf *chainFlags) registry(opts *bind.CallOpts, contract interface {
	TappRegistry(*bind.CallOpts) (common.Address, error)
}) (common.Address, error) {
	if cf.tapp != "" {
		return common.HexToAddress(cf.tapp), nil
	}
	return contract.TappRegistry(opts)
}

// ── balance ──────────────────────────────────────────────────────────────────

func runBalance(args []string) {
	fs := flag.NewFlagSet("balance", flag.ExitOnError)
	cf := addChainFlags(fs)
	addrHex := fs.String("address", "", "Wallet address to check (defaults to --key address)")
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	providerHex := fs.String("provider", "", "Provider address (optional; shows nonce)")
	_ = fs.Parse(args)

	var walletAddr common.Address
	if *addrHex != "" {
		walletAddr = common.HexToAddress(*addrHex)
	} else {
		privKey := mustLoadKey(*keyHex)
		walletAddr = crypto.PubkeyToAddress(privKey.PublicKey)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	eth, contract := mustDialContract(ctx, cf.rpc, cf.contract)
	defer eth.Close()

	// Native wallet balance (gas)
	nativeBal, err := eth.BalanceAt(ctx, walletAddr, nil)
	if err != nil {
		fatalf("BalanceAt: %v", err)
	}

	opts := &bind.CallOpts{Context: ctx}
	fmt.Printf("Address:         %s\n", walletAddr.Hex())
	fmt.Printf("Wallet balance:  %s neuron  (%.6f 0G)  ← for gas\n", nativeBal, neuronTo0G(nativeBal))

	if *providerHex != "" {
		providerAddr := common.HexToAddress(*providerHex)
		bal, err := contract.GetBalance(opts, walletAddr, providerAddr)
		if err != nil {
			fatalf("GetBalance: %v", err)
		}
		fmt.Printf("Contract balance:%s neuron  (%.6f 0G)  ← for sandbox (provider %s)\n",
			bal.Balance, neuronTo0G(bal.Balance), providerAddr.Hex())

		nonce, err := contract.GetLastNonce(opts, walletAddr, providerAddr)
		if err != nil {
			fatalf("GetLastNonce: %v", err)
		}
		fmt.Printf("Nonce (vs provider): %s\n", nonce)

		earnings, err := contract.GetProviderEarnings(opts, providerAddr)
		if err != nil {
			fatalf("GetProviderEarnings: %v", err)
		}
		fmt.Printf("Provider earnings: %s neuron  (%.6f 0G)\n", earnings, neuronTo0G(earnings))
	} else {
		fmt.Println("(use --provider <addr> to see per-provider balance)")
	}
}

// ── deposit ──────────────────────────────────────────────────────────────────

func runDeposit(args []string) {
	fs := flag.NewFlagSet("deposit", flag.ExitOnError)
	cf := addChainFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	amount := fs.String("amount", "0.01", "Amount to deposit in 0G (e.g. 0.01)")
	providerHex := fs.String("provider", "", "Provider address to deposit for (required)")
	_ = fs.Parse(args)

	if *providerHex == "" {
		fatalf("--provider is required")
	}
	depositWei, err := parse0GAmountToNeuron(*amount)
	if err != nil {
		fatalf("--amount: %v", err)
	}

	privKey := mustLoadKey(*keyHex)
	userAddr := crypto.PubkeyToAddress(privKey.PublicKey)
	providerAddr := common.HexToAddress(*providerHex)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	eth, contract := mustDialContract(ctx, cf.rpc, cf.contract)
	defer eth.Close()
	chainID, err := cf.networkID(ctx, eth)
	if err != nil {
		fatalf("chain id: %v", err)
	}

	auth, err := bind.NewKeyedTransactorWithChainID(privKey, chainID)
	if err != nil {
		fatalf("build transactor: %v", err)
	}
	auth.Context = ctx

	auth.Value = depositWei

	fmt.Printf("User:     %s\n", userAddr.Hex())
	fmt.Printf("Provider: %s\n", providerAddr.Hex())
	fmt.Printf("Amount:   %s 0G (%s neuron)\n", strings.TrimSpace(*amount), depositWei)
	fmt.Printf("Contract: %s\n", cf.contract)

	fmt.Println("\n[1/1] Deposit...")
	tx, err := contract.Deposit(auth, userAddr, providerAddr)
	if err != nil {
		fatalf("Deposit: %v", err)
	}
	auth.Value = big.NewInt(0)
	fmt.Printf("      tx: %s\n", tx.Hash().Hex())
	if _, err := bind.WaitMined(ctx, eth, tx); err != nil {
		fatalf("wait mined: %v", err)
	}

	opts := &bind.CallOpts{Context: ctx}
	bal, _ := contract.GetBalance(opts, userAddr, providerAddr)
	fmt.Println("      confirmed ✓")
	fmt.Printf("\nNew balance (for provider %s): %s neuron  (%.6f 0G)\n",
		providerAddr.Hex(), bal.Balance, neuronTo0G(bal.Balance))
}

// ── acknowledge ──────────────────────────────────────────────────────────────

// runAcknowledge prints both the provider's commercial terms (from
// SandboxServing) and the app's trust root (from TappRegistry), then writes
// the ack to TappRegistry. Acknowledgement on the chain is a single
// tap.acknowledgeApp call, but the user needs both surfaces to make an
// informed decision — what they'll be charged AND what TEE code they're
// trusting.
func runAcknowledge(args []string) {
	fs := flag.NewFlagSet("acknowledge", flag.ExitOnError)
	cf := addChainFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	providerHex := fs.String("provider", "", "Provider address (required)")
	revoke := fs.Bool("revoke", false, "Revoke instead of acknowledge")
	yes := fs.Bool("yes", false, "Skip interactive confirmation (for scripts)")
	_ = fs.Parse(args)

	if *providerHex == "" {
		fatalf("--provider is required")
	}
	privKey := mustLoadKey(*keyHex)
	userAddr := crypto.PubkeyToAddress(privKey.PublicKey)
	providerAddr := common.HexToAddress(*providerHex)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	eth, contract := mustDialContract(ctx, cf.rpc, cf.contract)
	defer eth.Close()
	opts := &bind.CallOpts{Context: ctx}
	chainID, err := cf.networkID(ctx, eth)
	if err != nil {
		fatalf("chain id: %v", err)
	}
	registryAddr, err := cf.registry(opts, contract)
	if err != nil {
		fatalf("sandbox.tappRegistry: %v", err)
	}
	tapp, err := chain.NewTappRegistry(registryAddr, eth)
	if err != nil {
		fatalf("bind tappRegistry: %v", err)
	}

	// ── (A) SandboxServing: commercial terms ─────────────────────────────────
	svc, err := contract.Services(opts, providerAddr)
	if err != nil {
		fatalf("sandbox.services lookup: %v", err)
	}
	if svc.AppId == "" {
		fatalf("provider %s has not registered a service yet (no appId)", providerAddr.Hex())
	}

	// ── (B) TappRegistry: trust root ─────────────────────────────────────────
	appInfo, err := tapp.GetAppInfo(opts, svc.AppId)
	if err != nil {
		fatalf("tapp.getAppInfo: %v", err)
	}
	if appInfo.Owner == (common.Address{}) {
		fatalf("app %q is not registered in TappRegistry (or was unregistered)", svc.AppId)
	}
	// Sanity check: the provider's own key must be able to settle — it signs
	// the vouchers that charge this deposit bucket. A node-signer provider
	// must be an active node of the appId; a KMS provider must be bound to
	// the app's current instance (SandboxServing isActiveProvider). A
	// provider that can't settle makes an ack against it meaningless.
	binding, bindErr := contract.KmsBindings(opts, providerAddr)
	isKms := bindErr == nil && binding.Epoch.Sign() != 0
	active, err := contract.IsActiveProvider(opts, providerAddr)
	if err != nil {
		// A SandboxServing that predates isActiveProvider has only
		// node-signer providers.
		provNode, nerr := tapp.GetNode(opts, svc.AppId, providerAddr)
		if nerr != nil {
			fatalf("tapp.getNode: %v", nerr)
		}
		active = provNode.AddedAt.Sign() != 0
	}
	if !active {
		fatalf("trust mismatch: provider %s cannot settle for app %q (not an active TappRegistry node, or a KMS provider bound to an earlier instance of the app) — refuse to ack",
			providerAddr.Hex(), svc.AppId)
	}
	nodes, err := tapp.GetNodeList(opts, svc.AppId)
	if err != nil {
		fatalf("tapp.getNodeList: %v", err)
	}
	ackVersion, err := tapp.GetAckVersion(opts, svc.AppId)
	if err != nil {
		fatalf("tapp.getAckVersion: %v", err)
	}
	alreadyAcked, err := tapp.IsAcknowledged(opts, userAddr, svc.AppId)
	if err != nil {
		fatalf("tapp.isAcknowledged: %v", err)
	}

	// ── Print summary ────────────────────────────────────────────────────────
	fmt.Println()
	fmt.Printf("== Provider commercial terms (SandboxServing %s) ==\n", cf.contract)
	fmt.Printf("  URL:           %s\n", svc.Url)
	fmt.Printf("  AppId:         %s\n", svc.AppId)
	fmt.Printf("  Create fee:    %s neuron  (%.6f 0G per sandbox)\n",
		svc.CreateFee.String(), neuronTo0G(svc.CreateFee))
	fmt.Printf("  CPU price:     %s neuron/CPU/min\n", svc.PricePerCPUPerMin.String())
	fmt.Printf("  Mem price:     %s neuron/GB/min\n", svc.PricePerMemGBPerMin.String())
	fmt.Println()
	fmt.Printf("== Trust root (TappRegistry %s) ==\n", registryAddr.Hex())
	fmt.Printf("  App owner:     %s\n", appInfo.Owner.Hex())
	if isKms {
		fmt.Printf("  Provider:      %s   (the app's KMS key, bound to this app instance ✓)\n", providerAddr.Hex())
		fmt.Printf("                 verify it in a node's evidence: runtime_data.kms_keys, material %s\n", tee.ProviderMaterial)
	} else {
		fmt.Printf("  Provider node: %s   (active node of this app ✓)\n", providerAddr.Hex())
	}
	fmt.Printf("  Registered:    %s\n", time.Unix(appInfo.RegisteredAt.Int64(), 0).UTC().Format(time.RFC3339))
	fmt.Printf("  Ack version:   %s\n", ackVersion.String())
	fmt.Printf("  Compose hash:  0x%s\n", hex.EncodeToString(appInfo.ComposeHash))
	fmt.Printf("  Volumes hash:  0x%s\n", hex.EncodeToString(appInfo.VolumesHash))
	fmt.Printf("  Image hashes:  (%d)\n", len(appInfo.ImageHashes))
	for _, h := range appInfo.ImageHashes {
		fmt.Printf("                 %s\n", string(h))
	}
	fmt.Printf("  Active TEE nodes (%d):\n", len(nodes))
	for _, n := range nodes {
		ni, err := tapp.GetNode(opts, svc.AppId, n)
		if err != nil {
			fmt.Printf("    %s  (getNode error: %v)\n", n.Hex(), err)
			continue
		}
		fmt.Printf("    %s\n", n.Hex())
		fmt.Printf("      teeUrl: %s\n", ni.TeeUrl)
	}
	fmt.Println()
	fmt.Printf("User:            %s\n", userAddr.Hex())
	fmt.Printf("Current ack:     %v\n", alreadyAcked)
	fmt.Println()

	accept := !*revoke
	verb := "tapp.acknowledgeApp"
	if !accept {
		verb = "tapp.revokeAcknowledgement"
	}
	fmt.Printf("→ %s(%q)   on chain %s\n", verb, svc.AppId, chainID)

	if !*yes {
		fmt.Print("Proceed? [y/N]: ")
		reader := bufio.NewReader(os.Stdin)
		ans, _ := reader.ReadString('\n')
		ans = strings.TrimSpace(strings.ToLower(ans))
		if ans != "y" && ans != "yes" {
			fmt.Println("aborted")
			return
		}
	}

	auth, err := bind.NewKeyedTransactorWithChainID(privKey, chainID)
	if err != nil {
		fatalf("build transactor: %v", err)
	}
	auth.Context = ctx

	var tx *types.Transaction
	if accept {
		tx, err = tapp.AcknowledgeApp(auth, svc.AppId)
	} else {
		tx, err = tapp.RevokeAcknowledgement(auth, svc.AppId)
	}
	if err != nil {
		fatalf("%s: %v", verb, err)
	}
	fmt.Printf("      tx: %s\n", tx.Hash().Hex())
	if _, err := bind.WaitMined(ctx, eth, tx); err != nil {
		fatalf("wait mined: %v", err)
	}
	fmt.Println("      confirmed ✓")
}

// ── providers ────────────────────────────────────────────────────────────────

// runProviders discovers registered providers by scanning on-chain ServiceUpdated
// events, then reads each provider's current service info from the contract.
// No API URL required, only the RPC endpoint and the contract address.
func runProviders(args []string) {
	fs := flag.NewFlagSet("providers", flag.ExitOnError)
	cf := addChainFlags(fs)
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	eth, contract := mustDialContract(ctx, cf.rpc, cf.contract)
	defer eth.Close()

	fmt.Fprintln(os.Stderr, "Reading the chain since the contract was made, up to a minute ...")
	events, _, err := chain.ProviderEvents(ctx, eth, common.HexToAddress(cf.contract), 0)
	if err != nil {
		fatalf("providers: %v", err)
	}
	opts := &bind.CallOpts{Context: ctx}
	var found []listedProvider
	for _, addr := range providersOf(events) {
		svc, err := contract.Services(opts, addr)
		if err != nil {
			fatalf("sandbox.services(%s): %v", addr.Hex(), err)
		}
		if svc.AppId == "" {
			continue // removed since
		}
		if active, err := contract.IsActiveProvider(opts, addr); err == nil && !active {
			continue // cannot be acknowledged, nor settle
		}
		found = append(found, listedProvider{addr, svc.Url, svc.AppId, svc.CreateFee, svc.PricePerCPUPerMin, svc.PricePerMemGBPerMin})
	}
	printProviders(os.Stdout, found)
}

type listedProvider struct {
	address                              common.Address
	url, appID                           string
	createFee, perCPUPerMin, perGBPerMin *big.Int
}

func providersOf(events []chain.ProviderEvent) []common.Address {
	var addrs []common.Address
	for _, e := range events {
		if !slices.Contains(addrs, e.Provider) {
			addrs = append(addrs, e.Provider)
		}
	}
	return addrs
}

func printProviders(w io.Writer, found []listedProvider) {
	if len(found) == 0 {
		fmt.Fprintln(w, "No providers found on-chain.")
		return
	}
	perSec := func(perMin *big.Int) float64 { return neuronTo0G(new(big.Int).Div(perMin, big.NewInt(60))) }
	fmt.Fprintf(w, "Found %d provider(s) on-chain:\n\n", len(found))
	for i, p := range found {
		fmt.Fprintf(w, "[%d] %s\n", i+1, p.address.Hex())
		fmt.Fprintf(w, "    URL:         %s\n", p.url)
		fmt.Fprintf(w, "    Create fee:  %.4f 0G\n", neuronTo0G(p.createFee))
		fmt.Fprintf(w, "    CPU price:   %.6f 0G/CPU/sec  (%.4f 0G/CPU/min)\n", perSec(p.perCPUPerMin), neuronTo0G(p.perCPUPerMin))
		fmt.Fprintf(w, "    Mem price:   %.6f 0G/GB/sec   (%.4f 0G/GB/min)\n", perSec(p.perGBPerMin), neuronTo0G(p.perGBPerMin))
		fmt.Fprintf(w, "    AppId:       %s\n\n", p.appID)
	}
	if len(found) == 1 {
		fmt.Fprintf(w, "# To use this provider:\nexport PROVIDER=%s\nexport API=%s\n", found[0].address.Hex(), found[0].url)
	}
}

func mustParseBigInt(s string) *big.Int {
	n := new(big.Int)
	n.SetString(s, 10)
	return n
}

// ── create ───────────────────────────────────────────────────────────────────

func runCreate(args []string) {
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	snapshot := fs.String("snapshot", "", "Snapshot name to use as the sandbox base (optional)")
	imageHash := fs.String("image-hash", "", "Create from a snapshot that runs this image, whatever the provider calls it (sha256:64 hex)")
	sealedOnly := fs.Bool("sealed-only", false, "Create only on providers that take nothing but sealed sandboxes")
	regions := fs.String("region", "", "Comma-separated regions the provider must claim (e.g. eu-west,us-east)")
	name := fs.String("name", "", "Sandbox display name (optional; must not contain '.')")
	sealed := fs.Bool("sealed", false, "Create a sealed sandbox (blocks SSH and toolbox access)")
	sealID := fs.String("seal-id", "", "Optional caller-chosen seal_id (64 hex chars); random if unset")
	ports := fs.String("ports", "", "Comma-separated ports to expose publicly (e.g. 8080,3000); others require auth. Empty = none (a sealed sandbox: 8080)")
	providerApp := fs.String("provider-app", "", "Create on this provider app id only (through an account broker)")
	providers := fs.String("providers", "", "Comma-separated provider app ids the broker may choose from")
	maxHourlyUSD := fs.String("max-hourly-usd", "", "Refuse a sandbox above this price per hour in US dollars (e.g. 0.1)")
	size := fs.String("size", "", "The exact size of the sandbox: cpu,mem_gb,disk_gb (e.g. 2,4,10)")
	var envArgs multiString
	fs.Var(&envArgs, "env", "Env var KEY=VAL injected into container; repeatable")
	onBehalf := fs.String("on-behalf-of", "", "Order for this key, through a grant an app holds (an address)")
	_ = fs.Parse(args)

	if *snapshot == "" && *imageHash == "" {
		fatalf("--snapshot or --image-hash is required (custom cpu/memory is not supported; pick one from `snapshots`)")
	}

	var maxHourlyMicros int64
	if *maxHourlyUSD != "" {
		var err error
		maxHourlyMicros, err = parseHourlyMicros(*maxHourlyUSD)
		if err != nil {
			fatalf("--max-hourly-usd: %v", err)
		}
	}
	if *size != "" {
		if _, _, _, err := parseSizeSpec(*size); err != nil {
			fatalf("--size: %v", err)
		}
	}
	var regionList []string
	if *regions != "" {
		for _, r := range strings.Split(*regions, ",") {
			r = strings.TrimSpace(r)
			if r == "" {
				fatalf("--region must be a comma list of region names, got %q", *regions)
			}
			regionList = append(regionList, r)
		}
	}

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, createWait)

	body := map[string]any{}
	if *name != "" {
		body["name"] = *name
	}
	if *snapshot != "" {
		body["snapshot"] = *snapshot
	}
	if *sealed {
		body["sealed"] = true
	}
	if *sealID != "" {
		body["seal_id"] = *sealID
	}
	if *imageHash != "" {
		body["image_hash"] = *imageHash
	}
	if *sealedOnly {
		body["sealed_only"] = true
	}
	if len(regionList) > 0 {
		body["regions"] = regionList
	}
	if *providerApp != "" {
		body["provider_app_id"] = *providerApp
	}
	if *providers != "" {
		var allowed []string
		for _, p := range strings.Split(*providers, ",") {
			if p = strings.TrimSpace(p); p != "" {
				allowed = append(allowed, p)
			}
		}
		if len(allowed) == 0 {
			fatalf("--providers must name at least one provider app id")
		}
		body["providers"] = allowed
	}
	if *maxHourlyUSD != "" {
		body["max_hourly_micros"] = maxHourlyMicros
	}
	if *size != "" {
		cpu, mem, disk, _ := parseSizeSpec(*size)
		body["size"] = map[string]any{"cpu": cpu, "mem_gb": mem, "disk_gb": disk}
	}
	if *ports != "" {
		var portList []int
		for _, p := range strings.Split(*ports, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil {
				fatalf("--ports must be comma-separated integers, got %q", p)
			}
			portList = append(portList, n)
		}
		body["publicPorts"] = portList
	}
	if len(envArgs) > 0 {
		env := map[string]string{}
		for _, kv := range envArgs {
			i := strings.IndexByte(kv, '=')
			if i <= 0 {
				fatalf("--env must be KEY=VAL, got %q", kv)
			}
			env[kv[:i]] = kv[i+1:]
		}
		body["env"] = env
	}
	payloadBytes, _ := json.Marshal(body)

	createPath := "/api/sandbox"
	createPath += onBehalfOfQuery(client, *apiURL, *onBehalf)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodPost, createPath, "", payloadBytes)

	req, err := http.NewRequest(http.MethodPost, *apiURL+createPath, bytes.NewReader(payloadBytes))
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	respBody := readBody("create sandbox", sendRequest(client, req, "create sandbox"))

	if summary, ok := createSummary(respBody); ok {
		fmt.Println(summary)
	}
	var result map[string]any
	json.Unmarshal(respBody, &result) //nolint:errcheck
	fmt.Printf("Created sandbox: %s\n", prettyJSON(result))
}

// ── account ──────────────────────────────────────────────────────────────────

func leftToSpendWords(left *int64, sponsored bool) string {
	if left == nil {
		if sponsored {
			return "Paid by another account"
		}
		return "Only the account's owner sees what is left"
	}
	return "$" + microsToDollars(*left)
}

func runAccount(args []string) {
	fs := flag.NewFlagSet("account", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	jsonOut := fs.Bool("json", false, "Print the broker's answer as it came")
	onBehalf := fs.String("on-behalf-of", "", "Read the account of this key, through a grant an app holds (an address)")
	_ = fs.Parse(args)

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)

	accountPath := "/v1/account"
	accountPath += onBehalfOfQuery(client, *apiURL, *onBehalf)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodGet, accountPath, "", nil)
	req, err := http.NewRequest(http.MethodGet, *apiURL+accountPath, nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	respBody := readBody("account", sendRequest(client, req, "account"))
	if *jsonOut {
		fmt.Println(string(respBody))
		return
	}
	var answer struct {
		AccountID   string `json:"account_id"`
		PrincipalID string `json:"principal_id"`
		KeyAddress  string `json:"key_address"`
		Sponsored   bool   `json:"sponsored"`
		ResetsAt    int64  `json:"resets_at"`
		Serve       bool   `json:"serve"`
		Reason      string `json:"reason"`
		Balance     *int64 `json:"balance_micros"`
		Left        *int64 `json:"left_micros"`
		Running     int64  `json:"running_hourly_micros"`
		Spent       struct {
			TodayMicros int64 `json:"today_micros"`
			MonthMicros int64 `json:"month_micros"`
		} `json:"spent"`
		Sandboxes []struct {
			ID        string `json:"id"`
			State     string `json:"state"`
			AccountID string `json:"account_id"`
		} `json:"sandboxes"`
	}
	if err := json.Unmarshal(respBody, &answer); err != nil {
		fatalf("the broker's answer cannot be read: %v", err)
	}
	left := leftToSpendWords(answer.Left, answer.Sponsored)
	if *onBehalf != "" {
		// All that an app learns about the key it orders for.
		if answer.Serve {
			fmt.Println("May run sandboxes: yes")
		} else {
			fmt.Printf("May run sandboxes: no (%s)\n", answer.Reason)
		}
		if !answer.Sponsored && answer.Left != nil {
			fmt.Printf("Left: %s\n", left)
		}
		return
	}
	fmt.Printf("Account %s, principal %s\n", answer.AccountID, answer.PrincipalID)
	if answer.KeyAddress != "" {
		fmt.Printf("Wallet: %s\n", answer.KeyAddress)
	}
	if answer.Sponsored {
		fmt.Println("Paid by: another 0G account")
	}
	if answer.ResetsAt != 0 {
		fmt.Printf("Goes on by itself: %s\n", time.Unix(answer.ResetsAt, 0).Local().Format("2006-01-02 15:04"))
	}
	switch {
	case answer.Sponsored:
	case answer.Balance == nil:
		fmt.Printf("Left: %s\n", left)
	default:
		sign, balance := "", *answer.Balance
		if balance < 0 {
			sign, balance = "-", -balance
		}
		fmt.Printf("Balance: %s$%s\n", sign, microsToDollars(balance))
		if answer.Left != nil {
			fmt.Printf("For sandboxes now: %s\n", left)
		}
	}
	fmt.Printf("Running: $%s per hour\n", microsToDollars(answer.Running))
	fmt.Printf("Spent today: $%s\n", microsToDollars(answer.Spent.TodayMicros))
	fmt.Printf("Spent this month: $%s\n", microsToDollars(answer.Spent.MonthMicros))
	fmt.Printf("Open sandboxes: %d\n", len(answer.Sandboxes))
	for _, sb := range answer.Sandboxes {
		line := fmt.Sprintf("  %s  %s", sb.ID, sb.State)
		if sb.AccountID != "" {
			line += "  paid by account " + sb.AccountID
		}
		fmt.Println(line)
	}
}

// ── list ─────────────────────────────────────────────────────────────────────

func runList(args []string) {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	onBehalf := fs.String("on-behalf-of", "", "List what this app ordered for this key (an address)")
	_ = fs.Parse(args)

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	listPath := "/api/sandbox"
	listPath += onBehalfOfQuery(client, *apiURL, *onBehalf)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodGet, listPath, "", nil)

	req, err := http.NewRequest(http.MethodGet, *apiURL+listPath, nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	respBody := readBody("list sandboxes", sendRequest(client, req, "list sandboxes"))

	var result []any
	if err := json.Unmarshal(respBody, &result); err != nil {
		fmt.Println(string(respBody))
		return
	}
	if len(result) == 0 {
		fmt.Println("No sandboxes.")
		return
	}
	for _, s := range result {
		fmt.Println(prettyJSON(s))
	}
}

// ── stop ─────────────────────────────────────────────────────────────────────

func runStop(args []string) {
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	id := fs.String("id", "", "Sandbox ID (required)")
	_ = fs.Parse(args)

	if *id == "" {
		fatalf("--id is required")
	}
	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodPost, "/api/sandbox/"+*id+"/stop", *id, nil)

	req, err := http.NewRequest(http.MethodPost, *apiURL+"/api/sandbox/"+*id+"/stop", nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	resp := sendRequest(client, req, "stop sandbox")
	if resp.StatusCode == http.StatusAccepted {
		resp.Body.Close()
		fmt.Println("The provider has not confirmed the stop yet; running is not charged any more.")
		return
	}
	readBody("stop sandbox", resp)
	fmt.Printf("Stopped sandbox %s\n", *id)
}

// ── delete ───────────────────────────────────────────────────────────────────

func runDelete(args []string) {
	fs := flag.NewFlagSet("delete", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	id := fs.String("id", "", "Sandbox ID (required)")
	_ = fs.Parse(args)

	if *id == "" {
		fatalf("--id is required")
	}
	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodDelete, "/api/sandbox/"+*id, *id, nil)

	req, err := http.NewRequest(http.MethodDelete, *apiURL+"/api/sandbox/"+*id, nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	resp := sendRequest(client, req, "delete sandbox")
	if resp.StatusCode == http.StatusAccepted {
		resp.Body.Close()
		fmt.Printf("Deleting sandbox %s: the provider has not confirmed it yet\n", *id)
		return
	}
	readBody("delete sandbox", resp)
	fmt.Printf("Deleted sandbox %s\n", *id)
}

// ── exec ─────────────────────────────────────────────────────────────────────

// runExec runs a shell command inside a sandbox via the toolbox API and prints stdout/stderr.
func runExec(args []string) {
	fs := flag.NewFlagSet("exec", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	id := fs.String("id", "", "Sandbox ID (required)")
	command := fs.String("cmd", "", "Shell command to run (required)")
	timeout := fs.Int("timeout", 30, "Timeout in seconds")
	_ = fs.Parse(args)

	if *id == "" {
		fatalf("--id is required")
	}
	if *command == "" {
		fatalf("--cmd is required")
	}

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, execWait(*timeout))
	body, _ := json.Marshal(map[string]any{"command": *command, "timeout": *timeout})
	path := "/api/toolbox/" + *id + "/toolbox/process/execute"
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodPost, path, *id, body)

	req, err := http.NewRequest(http.MethodPost, *apiURL+path, bytes.NewReader(body))
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)
	req.Header.Set("Content-Type", "application/json")

	respBody := readBody("exec", sendRequest(client, req, "exec"))

	var result struct {
		ExitCode int    `json:"exitCode"`
		Result   string `json:"result"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		fmt.Print(string(respBody))
		return
	}
	printSandboxOutput(*id, *command, result.Result, result.ExitCode)
	if result.ExitCode != 0 {
		os.Exit(result.ExitCode)
	}
}

// printSandboxOutput renders sandbox output in a bordered box with ANSI colors.
func printSandboxOutput(id, command, output string, exitCode int) {
	const (
		cyan  = "\033[36m"
		red   = "\033[31m"
		reset = "\033[0m"
		width = 80
		inner = width - 2 // inside the borders
	)

	shortID := id
	if len(id) > 8 {
		shortID = id[:8]
	}

	runeWidth := utf8.RuneCountInString

	// Truncate command if too long for header
	label := fmt.Sprintf(" sandbox:%s  $ %s ", shortID, command)
	for runeWidth(label) > inner {
		runes := []rune(label)
		label = string(runes[:len(runes)-1])
	}
	labelPadded := label + strings.Repeat(" ", inner-runeWidth(label))

	statusMark := " ok "
	borderColor := cyan
	if exitCode != 0 {
		statusMark = fmt.Sprintf(" exit %d ", exitCode)
		borderColor = red
	}
	bottomFill := strings.Repeat("─", inner-runeWidth(statusMark))

	fmt.Print(cyan + "┌" + strings.Repeat("─", inner) + "┐" + reset + "\n")
	fmt.Print(cyan + "│" + reset + labelPadded + cyan + "│" + reset + "\n")

	if output != "" {
		fmt.Print(cyan + "├" + strings.Repeat("─", inner) + "┤" + reset + "\n")
		lineWidth := inner - 2 // 1 space padding each side
		for _, line := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
			runes := []rune(line)
			for len(runes) > lineWidth {
				fmt.Print(cyan + "│" + reset + " " + string(runes[:lineWidth]) + " " + cyan + "│" + reset + "\n")
				runes = runes[lineWidth:]
			}
			fmt.Printf("%s│%s %-*s %s│%s\n", cyan, reset, lineWidth, string(runes), cyan, reset)
		}
	}
	fmt.Print(borderColor + "└" + bottomFill + statusMark + "┘" + reset + "\n")
}

// ── toolbox ──────────────────────────────────────────────────────────────────

// runToolbox makes an arbitrary toolbox API call and prints the response.
func runToolbox(args []string) {
	fs := flag.NewFlagSet("toolbox", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	id := fs.String("id", "", "Sandbox ID (required)")
	action := fs.String("action", "", "Toolbox action path, e.g. files, git/status (required)")
	method := fs.String("method", "GET", "HTTP method")
	body := fs.String("body", "", "Request body (JSON)")
	_ = fs.Parse(args)

	if *id == "" {
		fatalf("--id is required")
	}
	if *action == "" {
		fatalf("--action is required")
	}

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, 0)
	target, err := url.ParseRequestURI("/api/toolbox/" + *id + "/toolbox/" + strings.TrimPrefix(*action, "/"))
	if err != nil {
		fatalf("--action: %v", err)
	}
	target.RawQuery = strings.NewReplacer(" ", "%20", "#", "%23").Replace(target.RawQuery)
	path := target.RequestURI() // as it is sent: what is signed must be the same
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), strings.ToUpper(*method), path, *id, []byte(*body))

	req, err := http.NewRequest(strings.ToUpper(*method), *apiURL+path, strings.NewReader(*body))
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)
	if *body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp := sendRequest(client, req, "toolbox")
	respBody := readBody("toolbox", resp)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") && json.Valid(respBody) {
		fmt.Println(prettyJSON(json.RawMessage(respBody)))
		return
	}
	os.Stdout.Write(respBody) //nolint:errcheck
}

// ── start ─────────────────────────────────────────────────────────────────────

func runStart(args []string) {
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	id := fs.String("id", "", "Sandbox ID (required)")
	_ = fs.Parse(args)

	if *id == "" {
		fatalf("--id is required")
	}

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodPost, "/api/sandbox/"+*id+"/start", *id, nil)

	url := *apiURL + "/api/sandbox/" + *id + "/start"
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	readBody("start", sendRequest(client, req, "start"))
	fmt.Printf("Started sandbox %s\n", *id)
}

// ── ssh-access ────────────────────────────────────────────────────────────────

// sshCommandAt puts the server's own host where the runtime wrote localhost.
func sshCommandAt(command, apiURL string) string {
	server, err := url.Parse(apiURL)
	if err != nil || server.Hostname() == "" || !strings.HasSuffix(command, "@localhost") {
		return command
	}
	return strings.TrimSuffix(command, "localhost") + server.Hostname()
}

// runSSHAccess fetches a temporary SSH token and prints the connect command.
func runSSHAccess(args []string) {
	fs := flag.NewFlagSet("ssh-access", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	id := fs.String("id", "", "Sandbox ID (required)")
	_ = fs.Parse(args)

	if *id == "" {
		fatalf("--id is required")
	}

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodPost, "/api/sandbox/"+*id+"/ssh-access", *id, nil)

	url := *apiURL + "/api/sandbox/" + *id + "/ssh-access"
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	body := readBody("ssh-access", sendRequest(client, req, "ssh-access"))

	var result struct {
		Token      string `json:"token"`
		ExpiresAt  string `json:"expiresAt"`
		SSHCommand string `json:"sshCommand"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		fatalf("parse response: %v", err)
	}

	fmt.Println(sshCommandAt(result.SSHCommand, *apiURL))
	if result.ExpiresAt != "" {
		fmt.Fprintf(os.Stderr, "Token expires: %s\n", result.ExpiresAt)
	}
	fmt.Fprintf(os.Stderr, "Password: %s\n", result.Token)
}

func runListings(args []string) {
	fs := flag.NewFlagSet("listings", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	jsonOut := fs.Bool("json", false, "Print the answer of the broker as it is")
	_ = fs.Parse(args)

	client := userHTTPClient(*tlsPin, otherWait)

	req, err := http.NewRequest(http.MethodGet, *apiURL+"/v1/listings", nil)
	if err != nil {
		fatalf("build request: %v", err)
	}

	resp := sendRequest(client, req, "listings")
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		fatalf("this address is not an account broker: it does not offer /v1/listings")
	}
	respBody := readBody("listings", resp)

	if *jsonOut {
		fmt.Println(string(respBody))
		return
	}
	lines, err := listingsLines(respBody)
	if err != nil {
		fmt.Println(string(respBody))
		return
	}
	if len(lines) == 0 {
		fmt.Println("No listings.")
		return
	}
	for _, line := range lines {
		fmt.Println(line)
	}
}

// runListSnapshots lists available Daytona snapshots.
// The /api/snapshots endpoint is public — no auth required.
func runListSnapshots(args []string) {
	fs := flag.NewFlagSet("snapshots", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	_ = fs.Parse(args)

	client := userHTTPClient(*tlsPin, otherWait)

	req, err := http.NewRequest(http.MethodGet, *apiURL+"/api/snapshots", nil)
	if err != nil {
		fatalf("build request: %v", err)
	}

	respBody := readBody("snapshots", sendRequest(client, req, "snapshots"))

	var result struct {
		Items []any `json:"items"`
		Total int   `json:"total"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		fmt.Println(string(respBody))
		return
	}
	if result.Total == 0 {
		fmt.Println("No snapshots.")
		return
	}
	for _, s := range result.Items {
		fmt.Println(prettyJSON(s))
	}
}

func runGrant(args []string) {
	fs := flag.NewFlagSet("grant", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	grantee := fs.String("grantee", "", "Grantee wallet address (required)")
	actions := fs.String("actions", "start,stop", "Comma-separated actions to allow (create, start, stop, delete)")
	validUntil := fs.Int64("valid-until", 0, "Grant end as unix seconds; 0 means no end, which a broker does not take")
	_ = fs.Parse(args)

	if *grantee == "" {
		fatalf("--grantee is required")
	}
	var allowed []string
	for _, a := range strings.Split(*actions, ",") {
		a = strings.TrimSpace(a)
		if a != "" {
			allowed = append(allowed, a)
		}
	}
	payload, _ := json.Marshal(map[string]any{"actions": allowed, "valid_until": *validUntil})

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	if *validUntil == 0 && serverInfoFor(client, *apiURL).isBroker() {
		fatalf("a broker takes only a grant with an end: give --valid-until, unix seconds, at most 366 days ahead")
	}
	msg, sig, walletAddr := signRequestPayload(privKey, providerAddressFor(client, *apiURL), http.MethodPost, "/api/grants", *grantee, payload, payload)

	req, err := http.NewRequest(http.MethodPost, *apiURL+"/api/grants", bytes.NewReader(payload))
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	respBody := readBody("grant", sendRequest(client, req, "grant"))
	fmt.Printf("Granted: %s\n", prettyJSON(json.RawMessage(respBody)))
}

func runGrants(args []string) {
	fs := flag.NewFlagSet("grants", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	_ = fs.Parse(args)

	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodGet, "/api/grants", "", nil)

	req, err := http.NewRequest(http.MethodGet, *apiURL+"/api/grants", nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	respBody := readBody("grants", sendRequest(client, req, "grants"))
	var result struct {
		Grants []any `json:"grants"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil || len(result.Grants) == 0 {
		fmt.Println("No grants.")
		return
	}
	for _, g := range result.Grants {
		fmt.Println(prettyJSON(g))
	}
}

func runRevokeGrant(args []string) {
	fs := flag.NewFlagSet("revoke-grant", flag.ExitOnError)
	apiURL, tlsPin := addAPIFlags(fs)
	keyHex := fs.String("key", "", "User private key (hex); or set USER_KEY env")
	grantee := fs.String("grantee", "", "Grantee wallet address (required)")
	_ = fs.Parse(args)

	if *grantee == "" {
		fatalf("--grantee is required")
	}
	privKey := mustLoadKey(*keyHex)
	client := userHTTPClient(*tlsPin, otherWait)
	path := "/api/grants/" + *grantee
	msg, sig, walletAddr := signRequest(privKey, providerAddressFor(client, *apiURL), http.MethodDelete, path, *grantee, nil)

	req, err := http.NewRequest(http.MethodDelete, *apiURL+path, nil)
	if err != nil {
		fatalf("build request: %v", err)
	}
	req.Header.Set("X-Wallet-Address", walletAddr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)

	respBody := readBody("revoke-grant", sendRequest(client, req, "revoke-grant"))
	fmt.Printf("Revoked: %s\n", string(respBody))
}

// ── Helpers ──────────────────────────────────────────────────────────────────

func signRequestPayload(privKey *ecdsa.PrivateKey, provider, method, path, resourceID string, body, messagePayload []byte) (signedMsg, sig, walletAddr string) {
	return signRequestCore(privKey, provider, method, path, resourceID, body, messagePayload)
}

// signRequest builds the three auth headers required by the billing proxy,
// bound to one request: path is the API path as the provider sees it
// ("/api/...", query included) and body the exact bytes that will be sent
// (nil for none) — the server rejects the signature for any other request.
// Returns (X-Signed-Message value, X-Wallet-Signature value, X-Wallet-Address value).
func signRequest(privKey *ecdsa.PrivateKey, provider, method, path, resourceID string, body []byte) (signedMsg, sig, walletAddr string) {
	return signRequestCore(privKey, provider, method, path, resourceID, body, nil)
}

func signRequestCore(privKey *ecdsa.PrivateKey, provider, method, path, resourceID string, body, messagePayload []byte) (signedMsg, sig, walletAddr string) {
	addr := crypto.PubkeyToAddress(privKey.PublicKey)

	nonceBuf := make([]byte, 16)
	rand.Read(nonceBuf) //nolint:errcheck
	nonce := hex.EncodeToString(nonceBuf)
	bodySum := sha256.Sum256(body)

	type signedRequest struct {
		Action     string          `json:"action"`
		BodySHA256 string          `json:"body_sha256"`
		ExpiresAt  int64           `json:"expires_at"`
		Nonce      string          `json:"nonce"`
		Payload    json.RawMessage `json:"payload"`
		Provider   string          `json:"provider,omitempty"`
		ResourceID string          `json:"resource_id"`
	}

	reqObj := signedRequest{
		Action:     method + ":" + path,
		BodySHA256: "0x" + hex.EncodeToString(bodySum[:]),
		ExpiresAt:  time.Now().Add(3 * time.Minute).Unix(),
		Nonce:      nonce,
		Payload:    json.RawMessage(`{}`),
		Provider:   provider,
		ResourceID: resourceID,
	}
	if len(messagePayload) > 0 {
		reqObj.Payload = json.RawMessage(messagePayload)
	}
	msgBytes, err := json.Marshal(reqObj)
	if err != nil {
		fatalf("marshal signed request: %v", err)
	}

	// EIP-191: keccak256("\x19Ethereum Signed Message:\n<len><msg>")
	prefix := fmt.Sprintf("\x19Ethereum Signed Message:\n%d", len(msgBytes))
	hash := crypto.Keccak256([]byte(prefix), msgBytes)

	sigBytes, err := crypto.Sign(hash, privKey)
	if err != nil {
		fatalf("sign: %v", err)
	}
	sigBytes[64] += 27 // V: 0/1 → 27/28 (Ethereum convention)

	return base64.StdEncoding.EncodeToString(msgBytes),
		"0x" + hex.EncodeToString(sigBytes),
		addr.Hex()
}

// mustLoadKey loads a private key from the flag value or USER_KEY env var.
func mustLoadKey(keyHex string) *ecdsa.PrivateKey {
	if keyHex == "" {
		keyHex = os.Getenv("USER_KEY")
	}
	if keyHex == "" {
		fatalf("private key required: use --key or USER_KEY env")
	}
	privKey, err := crypto.HexToECDSA(strings.TrimPrefix(keyHex, "0x"))
	if err != nil {
		fatalf("parse private key: %v", err)
	}
	return privKey
}

// mustDialContract dials the RPC and binds the SandboxServing contract.
func mustDialContract(ctx context.Context, rpcURL, contractHex string) (*ethclient.Client, *chain.SandboxServing) {
	if contractHex == "" {
		fatalf("settlement contract is required: set --contract or SETTLEMENT_CONTRACT env var (e.g. from broker GET /api/info)")
	}
	eth, err := ethclient.Dial(rpcURL)
	if err != nil {
		fatalf("dial rpc: %v", err)
	}
	contract, err := chain.NewSandboxServing(common.HexToAddress(contractHex), eth)
	if err != nil {
		eth.Close()
		fatalf("bind contract: %v", err)
	}
	_ = ctx
	return eth, contract
}

func parse0GAmountToNeuron(amount string) (*big.Int, error) {
	amount = strings.TrimSpace(amount)
	if amount == "" {
		return nil, fmt.Errorf("must not be empty")
	}

	value, ok := new(big.Rat).SetString(amount)
	if !ok {
		return nil, fmt.Errorf("must be a decimal number")
	}
	if value.Sign() <= 0 {
		return nil, fmt.Errorf("must be greater than zero")
	}

	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	scaled := new(big.Rat).Mul(value, new(big.Rat).SetInt(scale))
	if scaled.Denom().Cmp(big.NewInt(1)) != 0 {
		return nil, fmt.Errorf("has more than 18 decimal places")
	}
	return new(big.Int).Set(scaled.Num()), nil
}

func neuronTo0G(neuron *big.Int) float64 {
	f, _ := new(big.Float).Quo(
		new(big.Float).SetInt(neuron),
		new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)),
	).Float64()
	return f
}

func prettyJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

type multiString []string

func (m *multiString) String() string     { return strings.Join(*m, ",") }
func (m *multiString) Set(v string) error { *m = append(*m, v); return nil }

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
