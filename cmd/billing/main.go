package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/billing"
	"github.com/0gfoundation/0g-sandbox/internal/billingmode"
	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/0gfoundation/0g-sandbox/internal/config"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/events"
	"github.com/0gfoundation/0g-sandbox/internal/grants"
	"github.com/0gfoundation/0g-sandbox/internal/notice"
	"github.com/0gfoundation/0g-sandbox/internal/observability"
	"github.com/0gfoundation/0g-sandbox/internal/proxy"
	"github.com/0gfoundation/0g-sandbox/internal/registry"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/0gfoundation/0g-sandbox/internal/turns"
	"github.com/0gfoundation/0g-sandbox/internal/usage"
	"github.com/0gfoundation/0g-sandbox/internal/voucher"
	"github.com/0gfoundation/0g-sandbox/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "cancel-pending-settlement" {
		if err := runCancelPendingSettlement(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	log, _ := zap.NewProduction()
	defer log.Sync() //nolint:errcheck

	cfg, err := config.Load()
	if err != nil {
		log.Fatal("config load failed", zap.Error(err))
	}
	for _, warning := range cfg.Warnings() {
		log.Warn(warning)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// ── Redis ─────────────────────────────────────────────────────────────────
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
	})
	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Fatal("redis ping failed", zap.Error(err))
	}

	// ── TEE signing key ───────────────────────────────────────────────────────
	// Fetched from the tapp-daemon via gRPC in a real TDX environment, or from
	// MOCK_APP_PRIVATE_KEY when MOCK_TEE is set.
	appKey, err := tee.Get(ctx)
	if err != nil {
		log.Fatal("failed to retrieve TEE signing key", zap.Error(err))
	}
	cfg.Chain.TEEPrivateKey = appKey.PrivateKeyHex

	// ── Provider key ──────────────────────────────────────────────────────────
	// PROVIDER_KEY_SOURCE=kms: the provider is the app's KMS key — the same on
	// every boot, so balances, nonces and the service outlive a reboot.
	// Otherwise the provider is the TEE signer above, new with every
	// tapp-server restart. The TEE signer stays the node identity either way:
	// it endorses the KMS provider on chain; the stable provider signs sealed
	// container certificates and attestor TLS statements.
	var providerKeyInEvidence atomic.Bool
	if cfg.Chain.ProviderKeySource == "kms" {
		pk, err := tee.GetProviderKey(ctx)
		if err != nil {
			log.Fatal("failed to take the provider key from the KMS", zap.Error(err))
		}
		if !pk.InEvidence {
			log.Warn("tapp-server does not list the KMS provider key in the attestation evidence (tapp-server >= 0.11.0 does); only the on-chain endorsement ties it to this TEE",
				zap.String("provider", pk.Address.Hex()))
		}
		providerKeyInEvidence.Store(pk.InEvidence)
		cfg.Chain.ProviderPrivateKey = pk.PrivateKeyHex
	}

	// ── Chain client (TEE private key + ABI binding) ──────────────────────────
	onchain, err := chain.NewClient(cfg)
	if err != nil {
		log.Fatal("chain client init failed", zap.Error(err))
	}

	// Provider identity = the provider key's address: the KMS key under
	// PROVIDER_KEY_SOURCE=kms, else the TEE signer (v2). It keys the voucher
	// payee, the settler queue, and every provider-bound lookup below.
	providerAddr := onchain.ProviderAddress()
	providerHex := providerAddr.Hex()

	// The appId owner is resolved from the chain, never configured:
	// getAppInfo(BACKEND_APP_NAME).owner. It is the standing admin for
	// operator endpoints and is surfaced through /api/info. TTL-cached; on
	// lookup failure the last known value is served so a flaky RPC can't
	// lock the owner out mid-session.
	backendAppName := os.Getenv("BACKEND_APP_NAME")
	if backendAppName == "" {
		log.Warn("BACKEND_APP_NAME not set — app owner cannot be resolved; only ADMIN_ADDRESSES wallets are admins")
	}
	appOwnerFn := newAppOwnerResolver(onchain, backendAppName, appOwnerTTL, appOwnerStaleCap, appOwnerRetryEvery, log)
	if owner, err := appOwnerFn(ctx); err != nil {
		log.Warn("app owner not resolvable yet", zap.String("app_id", backendAppName), zap.Error(err))
	} else {
		log.Info("provider identity",
			zap.String("provider", providerHex),
			zap.String("key_source", cfg.Chain.ProviderKeySource),
			zap.String("node", onchain.NodeAddress().Hex()),
			zap.String("app_id", backendAppName),
			zap.String("owner", owner))
	}
	// A KMS provider is registered with this node's endorsement
	// (addOrUpdateKmsService); /api/info serves it to `cmd/provider register
	// --kms`. Deterministic, so computed once.
	var providerEndorsement string
	if onchain.KmsProvider() {
		if backendAppName == "" {
			log.Fatal("PROVIDER_KEY_SOURCE=kms requires BACKEND_APP_NAME: the provider is endorsed for that appId")
		}
		sig, err := onchain.KmsProviderEndorsement(backendAppName)
		if err != nil {
			log.Fatal("failed to endorse the KMS provider key", zap.Error(err))
		}
		providerEndorsement = "0x" + hex.EncodeToString(sig)
	}
	// Drift check: the service this signer is registered under must be bound
	// to the same appId we fetch our TEE key for. A mismatch means the key
	// and the on-chain registration point at different apps.
	if svcAppId, err := onchain.GetServiceAppId(ctx, providerAddr); err == nil && svcAppId != "" && backendAppName != "" && svcAppId != backendAppName {
		log.Error("appId drift: on-chain service appId != BACKEND_APP_NAME",
			zap.String("on_chain", svcAppId), zap.String("configured", backendAppName))
	}

	// ── Pricing: on-chain service registration is the source of truth ────────
	// Read per-resource prices and createFee from the contract so users can
	// verify the actual billing rate on the chain explorer.
	// Fall back to env vars only when the service is not yet registered.
	chainCPUPerSec, chainMemPerSec, createFee, err := onchain.GetServicePricing(ctx, providerAddr)
	if err != nil {
		log.Warn("could not read on-chain service pricing; falling back to env vars", zap.Error(err))
	}

	// Per-CPU price: on-chain takes priority; fall back to env var.
	pricePerCPUPerSec := chainCPUPerSec
	if pricePerCPUPerSec == nil || pricePerCPUPerSec.Sign() == 0 {
		pricePerCPUPerSec = new(big.Int)
		if cfg.Billing.PricePerCPUPerSec != "0" && cfg.Billing.PricePerCPUPerSec != "" {
			if _, ok := pricePerCPUPerSec.SetString(cfg.Billing.PricePerCPUPerSec, 10); !ok {
				log.Fatal("invalid PRICE_PER_CPU_PER_SEC")
			}
		}
		log.Info("using env PRICE_PER_CPU_PER_SEC (service not on-chain or zero)", zap.String("value", pricePerCPUPerSec.String()))
	} else {
		log.Info("using on-chain pricePerCPUPerSec", zap.String("value", pricePerCPUPerSec.String()))
	}

	// Per-mem price: on-chain takes priority; fall back to env var.
	pricePerMemGBPerSec := chainMemPerSec
	if pricePerMemGBPerSec == nil || pricePerMemGBPerSec.Sign() == 0 {
		pricePerMemGBPerSec = new(big.Int)
		if cfg.Billing.PricePerMemGBPerSec != "0" && cfg.Billing.PricePerMemGBPerSec != "" {
			if _, ok := pricePerMemGBPerSec.SetString(cfg.Billing.PricePerMemGBPerSec, 10); !ok {
				log.Fatal("invalid PRICE_PER_MEM_GB_PER_SEC")
			}
		}
		log.Info("using env PRICE_PER_MEM_GB_PER_SEC (service not on-chain or zero)", zap.String("value", pricePerMemGBPerSec.String()))
	} else {
		log.Info("using on-chain pricePerMemGBPerSec", zap.String("value", pricePerMemGBPerSec.String()))
	}

	// Flat compute price (legacy fallback when both per-resource prices are 0).
	// Seeded from env var; not read from chain anymore (chain now stores per-resource).
	computePricePerSec := new(big.Int)
	if pricePerCPUPerSec.Sign() == 0 && pricePerMemGBPerSec.Sign() == 0 {
		var ok bool
		computePricePerSec, ok = new(big.Int).SetString(cfg.Billing.ComputePricePerSec, 10)
		if !ok {
			log.Fatal("invalid COMPUTE_PRICE_PER_SEC")
		}
		log.Info("using flat COMPUTE_PRICE_PER_SEC (both per-resource prices are 0)", zap.String("value", computePricePerSec.String()))
	}

	// Create fee: on-chain takes priority; fall back to env var.
	if createFee == nil || createFee.Sign() == 0 {
		var ok bool
		createFee, ok = new(big.Int).SetString(cfg.Billing.CreateFee, 10)
		if !ok {
			log.Fatal("invalid CREATE_FEE")
		}
		log.Info("using env CREATE_FEE (service not on-chain)", zap.String("value", createFee.String()))
	} else {
		log.Info("using on-chain create fee", zap.String("value", createFee.String()))
	}

	signer := billing.NewSigner(
		onchain.ProviderKey(),
		onchain.ChainID(),
		onchain.ContractAddress(),
		providerAddr,
		rdb,
		onchain,
		log,
	)

	// ── Daytona client ────────────────────────────────────────────────────────
	dtona := daytona.NewClient(cfg.Daytona.APIURL, cfg.Daytona.AdminKey)

	// ── Billing event handler ─────────────────────────────────────────────────
	billingHandler := billing.NewEventHandler(
		rdb,
		providerHex,
		computePricePerSec,
		createFee,
		pricePerCPUPerSec,
		pricePerMemGBPerSec,
		cfg.Billing.VoucherIntervalSec,
		signer,
		log,
	)

	// Minimum balance = createFee + one voucher interval of compute fees (per-second pricing).
	minBalance := new(big.Int).Add(createFee, new(big.Int).Mul(computePricePerSec, big.NewInt(cfg.Billing.VoucherIntervalSec)))

	// ── Stop channels (settler and others → stop handlers, buffered) ──────────
	stopCh := make(chan settler.StopSignal, 100)
	accountStopCh := make(chan settler.StopSignal, 100)

	// ── Alerter ───────────────────────────────────────────────────────────────
	// Always construct: persists to Redis (for the dashboard) + logs even
	// without a webhook URL. With ALERT_WEBHOOK_URL set, also dispatches
	// to the configured destination (Slack/PagerDuty/etc).
	dedup := time.Duration(cfg.Alert.DedupWindowSec) * time.Second
	alerter := alert.NewWebhook(cfg.Alert.WebhookURL, providerHex, rdb, dedup, log)
	if cfg.Alert.WebhookURL != "" {
		log.Info("alert webhook configured", zap.Duration("dedup", dedup))
	} else {
		log.Info("alert webhook not configured — alerts persist to Redis + logs only")
	}

	// ── Goroutines ────────────────────────────────────────────────────────────
	// Recovery must start after stopCh is ready but before settler writes to it.
	go runPendingStopRecovery(ctx, rdb, stopCh, false, log)
	go runPendingStopRecovery(ctx, rdb, accountStopCh, true, log)
	// settler.Run also runs the pre-settle sweep (issue #69): each interval it
	// re-splits backlogged users' vouchers (queued + held) against their balance
	// — affordable prefix aggregates and settles, the rest parks as held debt,
	// unpayable sandboxes stop. O(1) guards keep steady state untouched.
	go settler.Run(ctx, cfg, rdb, onchain, signer, stopCh, alerter, log)
	// The voucher generator starts later, once proxyHandler exists: closing a
	// phantom session must deregister the broker-side entry through the same
	// callback the stop handler uses, and that callback lives on proxyHandler.
	// Its first tick is a full voucher interval away regardless, so the later
	// launch changes nothing.

	// Balance + queue depth + signer-mismatch monitors. All best-effort —
	// they surface problems but don't gate the hot path. Signer-mismatch in
	// particular is the only safety net against KMS rotation drift, since
	// INVALID_SIGNATURE on-chain emits no event and accumulates silently.
	go observability.RunBalanceMonitor(ctx, onchain, alerter, cfg.Alert.SettlerLowBalanceFactor, log)
	queueKey := fmt.Sprintf(voucher.VoucherQueueKeyFmt, providerHex)
	go observability.RunQueueDepthMonitor(ctx, rdb, queueKey, alerter, cfg.Alert.QueueBacklogThreshold, log)
	go observability.RunSignerMismatchMonitor(ctx, onchain, providerAddr, alerter, log)

	// ── HTTP server ───────────────────────────────────────────────────────────
	if cfg.Chain.ScanPublicKey == "" {
		log.Info("SCAN_PUBLIC_KEY is not set: the attestor's identity is taken from whichever scan this node's tapp names")
	}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	// Reject non-canonical paths (dot-segments, duplicate slashes) before any
	// routing: authorization binds to the :id param while the raw path is
	// forwarded to Daytona as admin, so a normalizing upstream would otherwise
	// execute a traversal against a different sandbox than the one authorized.
	r.Use(proxy.PathTraversalGuard())
	r.RedirectTrailingSlash = false // prevent 307 redirect on CORS preflight for /sandbox/:id
	r.Use(recoverPanics(log))
	r.Use(boundBodies())
	r.Use(func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Wallet-Address, X-Signed-Message, X-Wallet-Signature, Daytona-Admin-Key")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	})
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	// Provider home is the operator dashboard. The user-facing market page
	// (UserHTML) is served by the broker; end users reach providers through it.
	r.GET("/", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", web.DashboardHTML)
	})
	r.GET("/dashboard", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", web.DashboardHTML)
	})
	r.GET("/static/ethers.js", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", web.EthersJS)
	})
	r.GET("/static/logo.svg", func(c *gin.Context) {
		c.Data(http.StatusOK, "image/svg+xml", web.LogoSVG)
	})
	// Public providers list — returns known providers with their on-chain service data.
	r.GET("/api/providers", func(c *gin.Context) {
		type ProviderInfo struct {
			Address             string `json:"address"`
			URL                 string `json:"url"`
			AppId               string `json:"app_id"`
			PricePerCPUPerMin   string `json:"price_per_cpu_per_min"`
			PricePerCPUPerSec   string `json:"price_per_cpu_per_sec"`
			PricePerMemGBPerMin string `json:"price_per_mem_gb_per_min"`
			PricePerMemGBPerSec string `json:"price_per_mem_gb_per_sec"`
			CreateFee           string `json:"create_fee"`
		}
		// For now: just the configured provider.  Extend via KNOWN_PROVIDERS in the future.
		addrs := []string{providerHex}
		var providers []ProviderInfo
		for _, addr := range addrs {
			if addr == "" {
				continue
			}
			svcInfo, err := onchain.GetServiceInfo(c.Request.Context(), common.HexToAddress(addr))
			if err != nil || svcInfo == nil {
				continue
			}
			cpuPerSec := new(big.Int).Div(svcInfo.PricePerCPUPerMin, big.NewInt(60))
			memPerSec := new(big.Int).Div(svcInfo.PricePerMemGBPerMin, big.NewInt(60))
			providers = append(providers, ProviderInfo{
				Address:             addr,
				URL:                 svcInfo.URL,
				AppId:               svcInfo.AppId,
				PricePerCPUPerMin:   svcInfo.PricePerCPUPerMin.String(),
				PricePerCPUPerSec:   cpuPerSec.String(),
				PricePerMemGBPerMin: svcInfo.PricePerMemGBPerMin.String(),
				PricePerMemGBPerSec: memPerSec.String(),
				CreateFee:           svcInfo.CreateFee.String(),
			})
		}
		if providers == nil {
			providers = []ProviderInfo{}
		}
		c.JSON(http.StatusOK, providers)
	})

	// ownerForInfo returns the resolved app owner or "" — /api/info is
	// best-effort display, not an auth surface.
	ownerForInfo := func(ctx context.Context) string {
		owner, err := appOwnerFn(ctx)
		if err != nil {
			return ""
		}
		return owner
	}
	var accountCheckin *acctusage.Checkin
	snapshotDigests := registry.NewDigestCache(func(ctx context.Context, img proxy.SnapshotImage) (string, error) {
		return img.CertifiedHash(ctx, log)
	})

	rpcOrigin := cfg.Chain.RPCURL
	if u, err := url.Parse(cfg.Chain.RPCURL); err == nil {
		rpcOrigin = u.Scheme + "://" + u.Host
	}
	r.GET("/api/info", func(c *gin.Context) {
		ctx := c.Request.Context()
		settlerAddr := onchain.SettlerAddress()

		// Signer health — derived from sandbox.services[provider].appId and
		// whether the provider key may settle (IsProviderActive: a node-signer
		// provider is an active node; a KMS provider is bound to the app's
		// current instance). All on-chain readable; no admin wallet required.
		// `local` is the node's TEE signer — the node identity, and with a
		// node-signer provider the provider itself.
		nodeAddr := onchain.NodeAddress()
		signer := gin.H{"local": nodeAddr.Hex(), "status": "unknown"}
		appId, appErr := onchain.GetServiceAppId(ctx, providerAddr)
		if appErr != nil {
			signer["error"] = appErr.Error()
		} else if appId == "" {
			signer["status"] = "unregistered"
		} else {
			signer["app_id"] = appId
			active, activeErr := onchain.IsProviderActive(ctx)
			if activeErr != nil {
				signer["error"] = activeErr.Error()
			} else if active {
				signer["status"] = "aligned"
			} else {
				signer["status"] = "mismatch"
			}
			if onchain.KmsProvider() {
				// The node itself must be an active node too: the KMS serves
				// the provider key, and the attestor accepts sealed
				// attestations, only from one.
				if isNode, nodeErr := onchain.IsActiveNode(ctx, appId, nodeAddr); nodeErr == nil {
					signer["node_active"] = isNode
				}
			}
		}

		// Settler balance — also public (any chain RPC reveals wallet balance).
		settler := gin.H{"address": settlerAddr.Hex(), "status": "unknown"}
		if bal, err := onchain.BalanceAt(ctx, settlerAddr); err == nil {
			if gasPrice, gErr := onchain.SuggestGasPrice(ctx); gErr == nil {
				oneTx := new(big.Int).Mul(gasPrice, big.NewInt(300_000))
				warningThreshold := new(big.Int).Mul(oneTx, big.NewInt(cfg.Alert.SettlerLowBalanceFactor))
				status := "healthy"
				switch {
				case bal.Cmp(oneTx) < 0:
					status = "critical"
				case bal.Cmp(warningThreshold) < 0:
					status = "warning"
				}
				settler["balance_wei"] = bal.String()
				settler["gas_price_wei"] = gasPrice.String()
				settler["one_tx_cost_wei"] = oneTx.String()
				settler["warning_threshold_wei"] = warningThreshold.String()
				settler["status"] = status
			}
		}

		info := gin.H{
			"contract_address":      cfg.Chain.ContractAddress,
			"provider_address":      providerHex,
			"provider_key_source":   cfg.Chain.ProviderKeySource,
			"node_address":          nodeAddr.Hex(),
			"owner_address":         ownerForInfo(c.Request.Context()),
			"app_id":                backendAppName,
			"chain_id":              cfg.Chain.ChainID,
			"rpc_url":               rpcOrigin,
			"compute_price_per_sec": computePricePerSec.String(),
			"create_fee":            createFee.String(),
			"voucher_interval_sec":  cfg.Billing.VoucherIntervalSec,
			"min_balance":           minBalance.String(),
			"sealed_only":           cfg.Server.SealedOnly,
			"signer":                signer,
			"settler":               settler,
		}
		if acctInfo := accountInfoObject(cfg.Account, accountCheckinState(accountCheckin)); acctInfo != nil {
			info["account"] = acctInfo
		}
		if onchain.KmsProvider() {
			// The node's endorsement for addOrUpdateKmsService, and whether
			// tapp-server lists the provider key in this node's evidence
			// (runtime_data.kms_keys, material tee.ProviderMaterial) — what
			// a client checks to pin the provider to an attested TEE.
			info["provider_endorsement"] = providerEndorsement
			info["provider_key_material"] = tee.ProviderMaterial
			info["provider_in_evidence"] = providerKeyInEvidence.Load()
		}
		c.JSON(http.StatusOK, info)
	})

	// The attestor's discovered identity: its app signer is an application
	// admin, and its TLS pins are what sealed containers authenticate it by.
	appIdentityResolve := scanCheckedResolve(cfg.Chain.ScanPublicKey, tee.ResolveAppIdentity, log, alerter, time.Minute)
	var attestor *attestorIdentity
	if cfg.Chain.AttestorAppID != "" {
		attestor = newAttestorIdentity(uint64(cfg.Chain.ChainID), cfg.Chain.TappRegistry,
			cfg.Chain.AttestorAppID, cfg.Chain.AttestorInstance, rdb, onchain, appIdentityResolve)
		if err := attestor.storeAuthorized(ctx); err != nil {
			log.Fatal("failed to store ATTESTOR_INSTANCE", zap.Error(err))
		}
		if cfg.Chain.AttestorInstance != "" {
			log.Info("attestor registration instance authorized by ATTESTOR_INSTANCE",
				zap.String("instance", cfg.Chain.AttestorInstance))
		}
	}
	// Public: the attestor's TLS pins signed by the provider key. Without an
	// attestor app or a KMS provider every request answers 503.
	var attestorPins proxy.AttestorTLSPins
	if attestor != nil && onchain.KmsProvider() {
		attestorPins = attestor.TLSPins
	}
	attestorTLS := proxy.NewAttestorTLS(onchain.ProviderKey(), onchain.ChainID().Uint64(),
		onchain.TappRegistryAddress(), attestorPins, log)
	r.GET("/api/attestor-tls", attestorTLS.Handle)

	// Public snapshots list — no signing required; snapshots are provider-managed
	// base images visible to all users.
	r.GET("/api/snapshots", snapshotListHandler(dtona, snapshotDigests))

	// Registry images — lists Docker images in the internal registry.
	// Used by the provider dashboard to populate the snapshot image dropdown.
	r.GET("/api/registry/images", func(c *gin.Context) {
		registryURL := cfg.Daytona.RegistryURL
		httpClient := &http.Client{Timeout: 10 * time.Second}
		resp, err := httpClient.Get(registryURL + "/v2/_catalog")
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "registry unavailable"})
			return
		}
		defer resp.Body.Close()
		var catalog struct {
			Repositories []string `json:"repositories"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&catalog); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "decode catalog"})
			return
		}
		var images []string
		for _, repo := range catalog.Repositories {
			// Skip internal Daytona sandbox images and backup archives.
			base := repo
			if idx := strings.LastIndex(repo, "/"); idx >= 0 {
				base = repo[idx+1:]
			}
			if strings.HasPrefix(base, "daytona-") || strings.HasPrefix(base, "backup-") {
				continue
			}
			tagsResp, err := httpClient.Get(registryURL + "/v2/" + repo + "/tags/list")
			if err != nil {
				continue
			}
			var tagList struct {
				Tags []string `json:"tags"`
			}
			json.NewDecoder(tagsResp.Body).Decode(&tagList) //nolint:errcheck
			tagsResp.Body.Close()
			for _, tag := range tagList.Tags {
				images = append(images, "registry:6000/"+repo+":"+tag)
			}
		}
		if images == nil {
			images = []string{}
		}
		c.JSON(http.StatusOK, images)
	})

	// Public sandbox list — no signing required, filters by ?wallet= query param.
	// Sandbox ownership is public (on-chain labels), so this exposes no sensitive data.
	r.GET("/api/sandbox_list", handleSandboxList(dtona))

	// Public read-only API surface — no wallet signature required.
	// Anything mounted here should be derivable from public chain RPC.
	apiPublic := r.Group("/api")
	var brokerAuth, brokerKnownAuth appauth.Resolver
	if cfg.Account.BrokerAppID != "" {
		if static, err := appauth.AppSignersFromEnv(os.Getenv("APP_SIGNERS"), os.Getenv("MOCK_TEE")); err != nil {
			log.Fatal("bad APP_SIGNERS", zap.Error(err))
		} else if static != nil {
			brokerAuth = static
			brokerKnownAuth = static
		} else {
			brokerIdentity := newAppIdentity("broker", uint64(cfg.Chain.ChainID), cfg.Chain.TappRegistry,
				cfg.Account.BrokerAppID, cfg.Account.BrokerInstance, rdb, onchain, appIdentityResolve)
			if err := brokerIdentity.storeAuthorized(ctx); err != nil {
				log.Fatal("failed to store BROKER_INSTANCE", zap.Error(err))
			}
			brokerIdentity.knownMaxAge = time.Duration(cfg.Account.IdentityMaxAgeSecs) * time.Second
			brokerIdentity.log = log.Named("acctidentity")
			brokerIdentity.alerter = alerter
			brokerAuth = newAppAuthResolver(brokerIdentity)
			brokerKnownAuth = brokerIdentity.KnownAppAuthResolver()
		}
	}
	brokerAppID := cfg.Account.BrokerAppID
	brokerTrust := func(appID string) bool { return brokerAppID != "" && appID == brokerAppID }
	walletAuth := auth.MiddlewareWithOptions(rdb, auth.Options{
		ProviderAddress:       providerHex,
		Strict:                cfg.Server.AuthStrict,
		RequireRequestBinding: cfg.Server.AuthRequireRequestBinding,
	})
	api := r.Group("/api", auth.AppOrWalletMiddlewareWithKnown(walletAuth, rdb, backendAppName, brokerAuth, brokerKnownAuth, brokerTrust, time.Now))
	proxyHandler := proxy.NewHandler(dtona, billingHandler, onchain, onchain, onchain, createFee, pricePerCPUPerSec, pricePerMemGBPerSec, computePricePerSec, providerHex, cfg.Chain.AdminList(), cfg.Server.SSHGatewayHost, rdb, log, cfg.Server.BrokerURL, onchain.ProviderKey(), onchain.ProviderKey(), cfg.Billing.VoucherIntervalSec)
	if cfg.Account.BrokerAppID != "" {
		proxyHandler.Account = &proxy.AccountRoute{
			Ledger:       acctusage.NewLedger(rdb),
			Rate:         proxy.AccountRate{CPUKSecMicros: cfg.Account.PriceCPUKSecMicros, MemGBKSecMicros: cfg.Account.PriceMemGBKSecMicros, DiskGBKMinMicros: cfg.Account.PriceDiskGBKMinMicros},
			MaxStaleSecs: cfg.Account.MaxStaleSecs,
		}
	}
	proxyHandler.Grants = &grants.Store{RDB: rdb}
	proxyHandler.SealIssuer = func(ctx context.Context) (proxy.SealIssuer, error) {
		epoch, err := onchain.GetSealedAppInstance(ctx, backendAppName)
		if err != nil {
			return proxy.SealIssuer{}, err
		}
		return proxy.SealIssuer{ChainID: onchain.ChainID().Uint64(), RegistryAddress: onchain.TappRegistryAddress(), AppID: backendAppName, RegisteredAt: epoch}, nil
	}
	proxyHandler.SealedOnly = cfg.Server.SealedOnly
	proxyHandler.AppOwner = appOwnerFn
	if attestor != nil {
		proxyHandler.AppAdmin = attestor.IsAppSigner
	}
	// A sandbox past its disk size is only stopped: archiving would copy its
	// filesystem into the registry and MinIO, which share the runner's volume.
	hooks := productionStopHooks(cfg.Account.BrokerAppID != "")
	if cfg.Usage.RunnerAPIURL != "" {
		runnerClient := usage.NewRunnerClient(cfg.Usage.RunnerAPIURL, cfg.Usage.RunnerAPIKey)
		usageMonitor := usage.NewMonitor(usage.Config{
			Interval:          time.Duration(cfg.Usage.PollSec) * time.Second,
			Enforce:           cfg.Usage.DiskEnforce,
			WarnFreeBytes:     cfg.Usage.DiskWarnFreeMiB << 20,
			Grace:             time.Duration(cfg.Usage.DiskGraceSec) * time.Second,
			VolumeAlertPct:    cfg.Usage.VolumeAlertPct,
			VolumeCriticalPct: cfg.Usage.VolumeCriticalPct,
			CreateBlockPct:    cfg.Usage.VolumeCreateBlockPct,
			OOMKillsPerHour:   cfg.Usage.OOMKillsPerHour,
			CPUPinnedAfter:    time.Duration(cfg.Usage.CPUPinnedHours * float64(time.Hour)),
		}, runnerClient, dtona, rdb, alerter,
			func(ctx context.Context, sandboxID string) error {
				return settler.QueueStop(ctx, rdb, stopCh, sandboxID, usage.ReasonDiskOverSize, log)
			}, log.Named("usage"))
		if cfg.Usage.Notices {
			// Each running sandbox is told what is coming, in its own
			// /run/0g/environment.json: disk, balance, maintenance.
			usageMonitor.EnableNotices(runnerClient,
				&notice.Balance{
					Chain: onchain, RDB: rdb, Provider: common.HexToAddress(providerHex),
					FallbackPricePerSec: computePricePerSec,
					Interval:            time.Duration(cfg.Billing.VoucherIntervalSec) * time.Second,
					Within:              time.Duration(cfg.Usage.BalanceNoticeMin) * time.Minute,
					Now:                 time.Now,
				},
				notice.MaintenanceSource{RDB: rdb, Now: time.Now})
		}
		proxyHandler.Usage = usageMonitor
		hooks.onStopped = append(hooks.onStopped, usageMonitor.OnStopped)
		go usageMonitor.Run(ctx)
		log.Info("usage monitoring on", zap.String("runner", cfg.Usage.RunnerAPIURL), zap.Bool("disk_enforce", cfg.Usage.DiskEnforce),
			zap.Bool("notices", cfg.Usage.Notices))
	} else {
		log.Info("usage monitoring off: RUNNER_API_URL not set")
	}
	proxyHandler.RegisterPublic(apiPublic)
	proxyHandler.Register(api)
	// Planned maintenance: every running sandbox is told (internal/notice).
	api.GET("/maintenance", notice.HandleGetMaintenance(rdb))
	api.PUT("/maintenance", notice.HandleSetMaintenance(rdb, proxyHandler.IsAdmin, time.Now))
	api.DELETE("/maintenance", notice.HandleClearMaintenance(rdb, proxyHandler.IsAdmin))
	go runStopHandler(ctx, stopCh, dtona, rdb, alerter, log, proxyHandler.BrokerDeregister, hooks)
	accountTurns := &turns.Turns{}
	if proxyHandler.Account != nil {
		accountTurns = &proxyHandler.Account.Turns
	}
	go newAccountStops(dtona, rdb, log, proxyHandler.BrokerDeregister, hooks, accountTurns).run(ctx, accountStopCh)
	go billing.RunGenerator(ctx, rdb, billingHandler, daytonaBillable{dtona}, proxyHandler.BrokerDeregister, log)
	if cfg.Account.BrokerAppID != "" {
		acctLedger := acctusage.NewLedger(rdb)
		sampler := acctusage.NewSampler(acctLedger, dtona, wallClock{}, log.Named("acctusage"), alerter)
		proxyHandler.Account.Retire = sampler.RetireOrder
		proxyHandler.Account.Orders = sampler.Orders
		sampler.Lookup = dtona
		sampler.QueueStop = func(stopCtx context.Context, sandboxID, reason string) error {
			return settler.QueueAccountStop(stopCtx, rdb, accountStopCh, sandboxID, reason, log)
		}
		go sampler.Run(ctx)
		go acctusage.NewReporter(acctusage.ReporterDeps{
			Ledger: acctLedger, Lister: dtona, SignKey: onchain.ProviderKey(),
			OwnAppID: backendAppName, BrokerAppID: cfg.Account.BrokerAppID, BrokerURL: cfg.Account.BrokerURL,
			MaxStaleSecs: cfg.Account.MaxStaleSecs,
			Mock:         os.Getenv("MOCK_TEE") == "true",
			Alerter:      alerter,
			QueueStop: func(stopCtx context.Context, sandboxID, reason string) error {
				return settler.QueueAccountStop(stopCtx, rdb, accountStopCh, sandboxID, reason, log)
			},
			Starts: &proxyHandler.Account.Starts,
			TLSPins: func(pinCtx context.Context) ([]string, error) {
				signer, pins, _, err := brokerKnownAuth.Resolve(pinCtx, cfg.Account.BrokerAppID)
				if err != nil {
					return nil, err
				}
				if signer == (common.Address{}) {
					return nil, errors.New("the broker's app id has no app signer")
				}
				return pins, nil
			},
			Now: time.Now, Log: log.Named("acctusage"),
		}).Run(ctx)
		accountCheckin = acctusage.NewCheckin(acctusage.CheckinDeps{
			SignKey: onchain.ProviderKey(), OwnAppID: backendAppName,
			BrokerAppID: cfg.Account.BrokerAppID, BrokerURL: cfg.Account.BrokerURL,
			PublicURL: cfg.Account.PublicURL, Mock: os.Getenv("MOCK_TEE") == "true",
			Alerter: alerter, Now: time.Now, Log: log.Named("acctusage"),
			TLSPins: func(pinCtx context.Context) ([]string, error) {
				signer, pins, _, err := brokerKnownAuth.Resolve(pinCtx, cfg.Account.BrokerAppID)
				if err != nil {
					return nil, err
				}
				if signer == (common.Address{}) {
					return nil, errors.New("the broker's app id has no app signer")
				}
				return pins, nil
			},
		})
		log.Info("account usage sampler on", zap.String("broker_app_id", cfg.Account.BrokerAppID), zap.String("broker_url", cfg.Account.BrokerURL))
	}

	// Admin-only: pull an image from an external registry into the internal registry.
	// The import runs synchronously (crane.Copy) — may take minutes for large images.
	api.POST("/registry/pull", func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if !proxyHandler.IsAdmin(wallet) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin only"})
			return
		}
		var req struct {
			Src      string `json:"src"`      // e.g. "docker.io/library/ubuntu:22.04"
			Name     string `json:"name"`     // target repo name under registry:6000/daytona/
			Tag      string `json:"tag"`      // target tag (must not be "latest")
			Username string `json:"username"` // optional src registry username
			Password string `json:"password"` // optional src registry password
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		if req.Src == "" || req.Name == "" || req.Tag == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "src, name, and tag are required"})
			return
		}
		dst, err := registry.Copy(c.Request.Context(), req.Src, req.Name, req.Tag, req.Username, req.Password)
		if err != nil {
			log.Warn("registry pull failed", zap.Error(err))
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, registry.ErrTagExists):
				status = http.StatusConflict
			case errors.Is(err, registry.ErrReservedTarget):
				status = http.StatusBadRequest
			}
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"image": dst})
	})

	// Admin-only: garbage-collect orphan derived tags. Lists every ":d-<hex>"
	// tag in the registry, removes those no longer referenced by any Daytona
	// snapshot. Pre-fix snapshots that were deleted before the snapshot-delete
	// hook existed left their derived tags behind — this drains that backlog.
	// Pass ?dry_run=true to preview without deleting.
	api.POST("/registry/gc", func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if !proxyHandler.IsAdmin(wallet) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin only"})
			return
		}
		dryRun := c.Query("dry_run") == "true"

		candidates, err := registry.ListDerivedTags(c.Request.Context(), cfg.Daytona.RegistryURL)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		snaps, err := dtona.ListSnapshots(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
			return
		}
		inUse := make(map[string]bool, len(snaps))
		for _, s := range snaps {
			if s.ImageName != "" {
				inUse[s.ImageName] = true
			}
		}

		deleted := []string{}
		kept := []string{}
		skipped := []map[string]string{}
		failed := []map[string]string{}
		for _, ref := range candidates {
			if inUse[ref] {
				kept = append(kept, ref)
				continue
			}
			if dryRun {
				deleted = append(deleted, ref)
				continue
			}
			if err := registry.DeleteTag(c.Request.Context(), ref); err != nil {
				if errors.Is(err, registry.ErrTagSharesManifest) {
					skipped = append(skipped, map[string]string{"tag": ref, "reason": err.Error()})
					continue
				}
				failed = append(failed, map[string]string{"tag": ref, "error": err.Error()})
				continue
			}
			deleted = append(deleted, ref)
		}

		c.JSON(http.StatusOK, gin.H{
			"dry_run":    dryRun,
			"candidates": len(candidates),
			"deleted":    deleted,
			"kept":       kept,
			"skipped":    skipped,
			"failed":     failed,
		})
	})

	// Admin-only: voucher backlog summary, grouped by (user, provider).
	// Scans up to voucher.MaxScanItems items; sets `truncated` when the queue
	// is bigger. `min_count` query param (default 1) — pass 2+ to hide
	// already-aggregated singleton rows.
	api.GET("/queue/summary", func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if !proxyHandler.IsAdmin(wallet) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin only"})
			return
		}
		minCount := 1
		if v := c.Query("min_count"); v != "" {
			if n, err := fmt.Sscanf(v, "%d", &minCount); err != nil || n != 1 {
				minCount = 1
			}
		}
		queueKey := fmt.Sprintf(voucher.VoucherQueueKeyFmt, providerHex)
		rows, scanned, truncated, err := voucher.SummarizeQueue(c.Request.Context(), rdb, queueKey, minCount)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"rows":      rows,
			"scanned":   scanned,
			"truncated": truncated,
			"limit":     voucher.MaxScanItems,
		})
	})

	// Admin-only: list contents of the dead-letter queue. Each entry is a
	// voucher the on-chain settle path rejected as a system config issue
	// (INVALID_SIGNATURE / PROVIDER_MISMATCH). They sit here until a human
	// requeues or discards them.
	api.GET("/queue/dlq", func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if !proxyHandler.IsAdmin(wallet) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin only"})
			return
		}
		entries, err := voucher.ListDLQ(c.Request.Context(), rdb, providerAddr)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"entries": entries})
	})

	// Admin-only: permanently drop a single DLQ voucher. This is the ONLY
	// outbound operation on the DLQ — there's no requeue. Re-injecting a
	// frozen voucher into the live billing pipeline breaks the implicit
	// user-trust contract (totalFee was computed under a possibly different
	// world state than the user's current ack), so DLQ entries are
	// historical records, not zombie invoices. See dlq.go for the full
	// rationale.
	api.POST("/queue/dlq/discard", func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if !proxyHandler.IsAdmin(wallet) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin only"})
			return
		}
		var req struct {
			User     string `json:"user"`
			Provider string `json:"provider"`
			Nonce    string `json:"nonce"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.User == "" || req.Provider == "" || req.Nonce == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user, provider, and nonce are required"})
			return
		}
		removed, err := voucher.DiscardFromDLQ(c.Request.Context(), rdb,
			common.HexToAddress(req.User),
			common.HexToAddress(req.Provider),
			req.Nonce,
		)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"removed": removed})
	})

	// Admin-only: collapse every queued voucher matching (user, provider) —
	// regardless of sandbox — into a single voucher with summed total_fee.
	// Uses WATCH-based atomic queue rewrite; safe against concurrent settler BLPOP.
	api.POST("/queue/aggregate", func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if !proxyHandler.IsAdmin(wallet) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin only"})
			return
		}
		var req struct {
			User     string `json:"user"`
			Provider string `json:"provider"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		if req.User == "" || req.Provider == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user and provider are required"})
			return
		}
		queueKey := fmt.Sprintf(voucher.VoucherQueueKeyFmt, providerHex)
		result, err := voucher.Aggregate(c.Request.Context(), rdb, queueKey,
			common.HexToAddress(req.User),
			common.HexToAddress(req.Provider),
		)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		// Audit trail: aggregations are otherwise invisible after the merged
		// voucher settles, since downstream events look the same as a normal
		// settle.
		if result != nil && result.Matched > 0 {
			_ = events.Push(c.Request.Context(), rdb, events.Event{
				Type:    events.TypeAggregated,
				Message: fmt.Sprintf("Aggregated %d vouchers for %s → 1 voucher (%s wei)", result.Matched, req.User, result.TotalFeeWei),
				User:    req.User,
				Amount:  result.TotalFeeWei,
			})
			log.Info("voucher aggregate",
				zap.String("by", wallet),
				zap.String("user", req.User),
				zap.String("provider", req.Provider),
				zap.Int("matched", result.Matched),
				zap.String("total_wei", result.TotalFeeWei),
			)
		}
		c.JSON(http.StatusOK, result)
	})

	// Admin-only: operator-internal state for the dashboard.
	// Returns voucher queue + DLQ depth and the recent alert history
	// (LPUSH'd by alert.Webhook). Signer-match and settler-balance health
	// live on the public `/api/info` instead, since both are derivable from
	// on-chain data.
	api.GET("/observability", func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if !proxyHandler.IsAdmin(wallet) {
			c.JSON(http.StatusForbidden, gin.H{"error": "admin only"})
			return
		}
		ctx := c.Request.Context()
		queueKey := fmt.Sprintf(voucher.VoucherQueueKeyFmt, providerHex)
		dlqKey := fmt.Sprintf(voucher.VoucherDLQKeyFmt, providerHex)
		depth, _ := rdb.LLen(ctx, queueKey).Result()
		dlqDepth, _ := rdb.LLen(ctx, dlqKey).Result()
		queueStatus := "ok"
		if depth > cfg.Alert.QueueBacklogThreshold {
			queueStatus = "backlogged"
		}
		recent, _ := alert.History(ctx, rdb, 50)
		c.JSON(http.StatusOK, gin.H{
			"queue": gin.H{
				"depth":     depth,
				"dlq_depth": dlqDepth,
				"threshold": cfg.Alert.QueueBacklogThreshold,
				"status":    queueStatus,
			},
			"alerts_recent": recent,
		})
	})

	srv := limitedServer(fmt.Sprintf(":%d", cfg.Server.Port), r)
	if cfg.Server.TLSEnabled {
		cert, err := tee.AppTLSCertificate(ctx, backendAppName)
		if err != nil {
			log.Fatal("app TLS initialization failed", zap.Error(err))
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	}

	log.Info("HTTP server starting", zap.Int("port", cfg.Server.Port), zap.Bool("tls", cfg.Server.TLSEnabled))
	if err := listenThenServe(srv, cfg.Server.TLSEnabled, func(err error) { log.Fatal("HTTP server error", zap.Error(err)) }); err != nil {
		log.Fatal("HTTP server error", zap.Error(err))
	}
	// The broker answers a check-in by calling this server, so it has to listen first.
	if accountCheckin != nil {
		go accountCheckin.Run(ctx)
	}

	// ── Graceful shutdown ─────────────────────────────────────────────────────
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	<-quit

	log.Info("shutting down...")
	cancel()

	// Archive all running sandboxes before exiting so they can be restarted
	// after the stack comes back up (state is backed up to object storage).
	archiveCtx, archiveCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer archiveCancel()
	archiveRunningOnShutdown(archiveCtx, dtona, log)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("HTTP server shutdown error", zap.Error(err))
	}
	log.Info("shutdown complete")
}

// listenThenServe returns once the port accepts connections; failed hears of an
// error after that.
func listenThenServe(srv *http.Server, withTLS bool, failed func(error)) error {
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	go func() {
		serve := srv.Serve
		if withTLS {
			serve = func(l net.Listener) error { return srv.ServeTLS(l, "", "") }
		}
		if err := serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed(err)
		}
	}()
	return nil
}

// archiveRunningOnShutdown archives all started/starting/stopped sandboxes so
// their container state is preserved in object storage across a redeploy.
func archiveRunningOnShutdown(ctx context.Context, dtona *daytona.Client, log *zap.Logger) {
	sandboxes, err := dtona.ListSandboxes(ctx)
	if err != nil {
		log.Error("shutdown: list sandboxes", zap.Error(err))
		return
	}
	for _, s := range sandboxes {
		state := strings.ToLower(s.State)
		switch state {
		case "started", "starting":
			// Stop first (Daytona requires stopped state before archive).
			if err := dtona.StopSandbox(ctx, s.ID); err != nil {
				log.Warn("shutdown: stop sandbox failed",
					zap.String("id", s.ID), zap.Error(err))
			}
			if err := dtona.WaitStopped(ctx, s.ID); err != nil {
				log.Warn("shutdown: wait stopped failed",
					zap.String("id", s.ID), zap.Error(err))
				continue
			}
			fallthrough // now stopped — archive below
		case "stopped":
			if err := dtona.ArchiveSandbox(ctx, s.ID); err != nil {
				log.Warn("shutdown: archive sandbox failed",
					zap.String("id", s.ID), zap.Error(err))
			} else {
				log.Info("shutdown: archived sandbox", zap.String("id", s.ID))
			}
		}
	}
}

// pendingStopRetryInterval is how often outstanding stop markers are re-queued
// after the startup pass. Package var so tests can shrink it.
var pendingStopRetryInterval = 5 * time.Minute

// runPendingStopRecovery re-queues outstanding stop markers, at startup and
// then on an interval.
//
// The marker is the durable intent behind a stop: the stop handler keeps it
// (and the billing session) when an archive fails, so the work can be retried
// rather than dropped. Retrying only at startup broke that promise in the
// worst possible way — startup is exactly when the Daytona API is least likely
// to be reachable, so the recovery pass ran at the one moment it was most
// likely to fail, and the marker then blocked persistStop from ever queueing
// another signal for that sandbox. A marker that survives one bad pass now
// gets another chance a few minutes later instead of waiting for the next
// restart.
//
// The account route's stops have a pass of their own: a full queue holds up the
// pass that fills it.
func runPendingStopRecovery(ctx context.Context, rdb *redis.Client, stopCh chan<- settler.StopSignal, account bool, log *zap.Logger) {
	ticker := time.NewTicker(pendingStopRetryInterval)
	defer ticker.Stop()
	for {
		recoverPendingStops(ctx, rdb, stopCh, account, log)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// recoverPendingStops scans stop:sandbox:* and re-queues any sandboxes that
// were scheduled for stop but not yet processed: those that QueueAccountStop
// queued with account, all others without. An order that still waits in
// stopCh is queued a second time here. That is harmless: the stop handler drops
// a signal whose marker is gone, and its step 0 recognises a terminal sandbox;
// accountStops knows the ones it already has.
func recoverPendingStops(ctx context.Context, rdb *redis.Client, stopCh chan<- settler.StopSignal, account bool, log *zap.Logger) {
	var cursor uint64
	for {
		keys, next, err := rdb.Scan(ctx, cursor, "stop:sandbox:*", 100).Result()
		if err != nil {
			log.Error("recoverPendingStops: scan", zap.Error(err))
			return
		}
		for _, key := range keys {
			sandboxID := key[len("stop:sandbox:"):]
			value, err := rdb.Get(ctx, key).Result()
			if err != nil {
				if !errors.Is(err, redis.Nil) {
					log.Error("recoverPendingStops: read marker; the next pass tries again", zap.String("sandbox", sandboxID), zap.Error(err))
				}
				continue
			}
			if settler.MarkerStopOnly(value) != account {
				continue
			}
			reason, token := settler.ParseStopMarkerValue(value)
			select {
			case stopCh <- settler.StopSignal{SandboxID: sandboxID, Reason: reason, Token: token, StopOnly: account}:
				log.Info("recovered pending stop", zap.String("sandbox", sandboxID), zap.String("reason", reason))
			case <-ctx.Done():
				return
			}
		}
		if next == 0 {
			break
		}
		cursor = next
	}
}

// runStopHandler consumes StopSignals, archives the sandbox (preserving state in
// object storage so it can be restarted later), and cleans up Redis.
// stopHooks let other components shape the stop pipeline without it knowing
// them.
type stopHooks struct {
	// keep lists stop reasons whose sandboxes are only stopped: their
	// filesystem stays in place, without an archive.
	keep map[string]bool
	// onStopped run after every completed stop, whatever its reason.
	onStopped       []func(ctx context.Context, sandboxID string)
	accountRoute    bool
	labelRetryDelay time.Duration
}

func productionStopHooks(accountRouteOn bool) stopHooks {
	return stopHooks{keep: map[string]bool{usage.ReasonDiskOverSize: true}, accountRoute: accountRouteOn, labelRetryDelay: 30 * time.Second}
}

func (h stopHooks) stopped(ctx context.Context, sandboxID string) {
	for _, f := range h.onStopped {
		f(ctx, sandboxID)
	}
}

const labelDecisionMaxTries = 10

var stopMarkerDelIfOwned = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
for _, w in ipairs(ARGV) do
	if v == w then
		return redis.call('DEL', KEYS[1])
	end
end
return 0`)

func ownedMarkerValues(sig settler.StopSignal) []interface{} {
	if sig.Token == "" {
		if sig.StopOnly {
			return []interface{}{sig.Reason, sig.Reason + "|account"}
		}
		return []interface{}{sig.Reason}
	}
	if sig.StopOnly {
		return []interface{}{sig.Reason + "|" + sig.Token + "|account", sig.Reason + "|" + sig.Token}
	}
	return []interface{}{sig.Reason + "|" + sig.Token}
}

func stopSuperseded(ctx context.Context, rdb *redis.Client, sig settler.StopSignal) bool {
	if sig.Token == "" {
		return false
	}
	value, err := rdb.Get(ctx, "stop:sandbox:"+sig.SandboxID).Result()
	if errors.Is(err, redis.Nil) {
		return true
	}
	return err == nil && !slices.Contains(ownedMarkerValues(sig), any(value))
}

type labelFailCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func newLabelFailCounter() *labelFailCounter {
	return &labelFailCounter{counts: map[string]int{}}
}

func (c *labelFailCounter) add(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[id]++
	return c.counts[id]
}

func (c *labelFailCounter) reset(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.counts, id)
}

func (c *labelFailCounter) count(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[id]
}

var stopLabelFails = newLabelFailCounter()

func runStopHandler(ctx context.Context, stopCh chan settler.StopSignal, dtona *daytona.Client, rdb *redis.Client, alerter alert.Alerter, log *zap.Logger, deregisterBroker func(context.Context, string), hooks stopHooks) {
	for {
		select {
		case sig := <-stopCh:
			if stopSuperseded(ctx, rdb, sig) {
				log.Info("stop skipped: this stop order was already carried out or replaced by a newer one",
					zap.String("sandbox", sig.SandboxID),
					zap.String("reason", sig.Reason),
				)
				stopLabelFails.reset(sig.SandboxID)
				continue
			}
			// Step 0: skip stale/duplicate kill orders. A backlog of
			// INSUFFICIENT_BALANCE rejections for the same sandbox (or a marker
			// recovered on restart after the sandbox was already archived) would
			// otherwise re-run the ~30s stop→wait→archive round-trip against an
			// already-terminal sandbox — the "kill storm" of #69. If it is already
			// archived, just clean up markers and move on.
			if d := classifySandbox(ctx, dtona, sig.SandboxID); d != dispositionActive {
				log.Info("stop skipped: sandbox already terminal; cleaning up markers",
					zap.String("sandbox", sig.SandboxID),
					zap.String("reason", sig.Reason),
					zap.Bool("gone", d == dispositionGone),
				)
				rdb.Del(ctx, "billing:compute:"+sig.SandboxID) //nolint:errcheck
				rdb.Del(ctx, "stop:sandbox:"+sig.SandboxID)    //nolint:errcheck
				stopLabelFails.reset(sig.SandboxID)
				if deregisterBroker != nil {
					deregisterBroker(ctx, sig.SandboxID)
				}
				continue
			}
			// Daytona requires stopped state before archive.
			// Step 1: stop (removes container from runner).
			if err := dtona.StopSandbox(ctx, sig.SandboxID); err != nil {
				log.Warn("stop sandbox failed (may already be stopped/archived)",
					zap.String("sandbox", sig.SandboxID),
					zap.Error(err),
				)
			}
			// Step 2: wait for stopped state (stop is async in Daytona).
			// Use a 2-minute timeout so a stuck archive job doesn't block this goroutine forever.
			waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			waitErr := dtona.WaitStopped(waitCtx, sig.SandboxID)
			if waitErr != nil {
				log.Warn("wait stopped failed",
					zap.String("sandbox", sig.SandboxID),
					zap.Error(waitErr),
				)
			}
			cancel()
			if hooks.keep[sig.Reason] {
				finishStopWithoutArchive(ctx, sig, waitErr, rdb, log, deregisterBroker, hooks)
				continue
			}
			acct, acctErr := decideAccount(ctx, hooks.accountRoute, dtona, rdb, sig.SandboxID)
			if acctErr != nil {
				if stopLabelFails.add(sig.SandboxID) >= labelDecisionMaxTries {
					log.Error("stop handler: could not decide account vs chain after every try; giving up and removing the stop marker",
						zap.String("sandbox", sig.SandboxID), zap.Error(acctErr))
					markerOutcome := "the stop marker store errored; the marker state is unknown"
					if n, err := stopMarkerDelIfOwned.Run(ctx, rdb,
						[]string{"stop:sandbox:" + sig.SandboxID},
						ownedMarkerValues(sig)...).Int(); err != nil {
						log.Error("stop handler: the stop marker store errored on the give-up delete",
							zap.String("sandbox", sig.SandboxID), zap.Error(err))
					} else if n == 1 {
						markerOutcome = "the stop marker was removed so the next stop signal starts afresh"
						log.Info("stop handler: the stop marker was removed on give-up",
							zap.String("sandbox", sig.SandboxID))
					} else {
						markerOutcome = "the stop marker was left in place because it belongs to a newer signal"
						log.Error("stop handler: the stop marker belongs to a newer signal; leaving it in place",
							zap.String("sandbox", sig.SandboxID), zap.Int64("removed", int64(n)))
					}
					alerter.Notify(ctx, alert.Kind("stop_label_decision_gave_up"), alert.SeverityCritical,
						"Stop handler: the account decision failed ten times in a row; "+markerOutcome,
						map[string]any{"sandbox": sig.SandboxID, "reason": sig.Reason})
					stopLabelFails.reset(sig.SandboxID)
					continue
				}
				log.Error("stop handler: could not decide account vs chain; re-queued after a delay",
					zap.String("sandbox", sig.SandboxID), zap.Error(acctErr))
				go func(sig settler.StopSignal) {
					select {
					case <-ctx.Done():
					case <-time.After(hooks.labelRetryDelay):
						select {
						case stopCh <- sig:
						case <-ctx.Done():
						}
					}
				}(sig)
				continue
			}
			stopLabelFails.reset(sig.SandboxID)
			if acct {
				finishStopWithoutArchive(ctx, sig, waitErr, rdb, log, deregisterBroker, hooks)
				continue
			}
			// Step 3: archive (backup filesystem to MinIO for later restore).
			// Only tear down billing + retry state once the sandbox is durably in
			// a terminal archived state. If archive fails and the sandbox is NOT
			// already archived, PRESERVE stop:sandbox:<id> so recoverPendingStops
			// retries on the next restart — deleting it here would strand a
			// still-running sandbox with no billing session (state drift + billing
			// loss). An already-archived sandbox is an idempotent success, so we
			// still clean up (avoids a poison-pill that never converges).
			if err := dtona.ArchiveSandbox(ctx, sig.SandboxID); err != nil {
				if classifySandbox(ctx, dtona, sig.SandboxID) == dispositionActive {
					log.Error("archive sandbox failed; preserving retry + billing state for recovery",
						zap.String("sandbox", sig.SandboxID),
						zap.Error(err),
					)
					alerter.Notify(ctx, alert.KindArchiveFailure, alert.SeverityCritical,
						"Sandbox archive failed — retry state preserved, will retry on restart",
						map[string]any{"sandbox": sig.SandboxID, "reason": sig.Reason, "error": err.Error()},
					)
					_ = events.Push(ctx, rdb, events.Event{
						Type:      events.TypeError,
						Message:   fmt.Sprintf("Sandbox %s archive failed: %s (retry state preserved)", sig.SandboxID, err.Error()),
						SandboxID: sig.SandboxID,
					})
					continue // leave stop:sandbox:<id> + billing:compute:<id> in place
				}
				log.Warn("archive returned error but sandbox is already archived; proceeding to cleanup",
					zap.String("sandbox", sig.SandboxID),
					zap.Error(err),
				)
			}
			rdb.Del(ctx, "billing:compute:"+sig.SandboxID) //nolint:errcheck
			rdb.Del(ctx, "stop:sandbox:"+sig.SandboxID)    //nolint:errcheck
			if deregisterBroker != nil {
				deregisterBroker(ctx, sig.SandboxID)
			}
			hooks.stopped(ctx, sig.SandboxID)
			log.Info("sandbox archived",
				zap.String("sandbox", sig.SandboxID),
				zap.String("reason", sig.Reason),
			)
			_ = events.Push(ctx, rdb, events.Event{
				Type:      events.TypeAutoStopped,
				Message:   fmt.Sprintf("Sandbox %s archived: %s", sig.SandboxID, sig.Reason),
				SandboxID: sig.SandboxID,
			})
		case <-ctx.Done():
			return
		}
	}
}

// finishStopWithoutArchive completes a stop whose reason keeps the sandbox's
// filesystem in place (stopHooks.keep). A stop that wasn't confirmed keeps the
// billing session and drops its marker, so whoever asked for it can ask again.
func finishStopWithoutArchive(ctx context.Context, sig settler.StopSignal, waitErr error, rdb *redis.Client, log *zap.Logger, deregisterBroker func(context.Context, string), hooks stopHooks) {
	if waitErr != nil {
		dropOwnMarker(ctx, rdb, sig, log)
		return
	}
	rdb.Del(ctx, "billing:compute:"+sig.SandboxID) //nolint:errcheck
	dropOwnMarker(ctx, rdb, sig, log)
	stopDone(ctx, sig, rdb, log, deregisterBroker, hooks)
}

func stopDone(ctx context.Context, sig settler.StopSignal, rdb *redis.Client, log *zap.Logger, deregisterBroker func(context.Context, string), hooks stopHooks) {
	if deregisterBroker != nil {
		deregisterBroker(ctx, sig.SandboxID)
	}
	hooks.stopped(ctx, sig.SandboxID)
	log.Info("sandbox stopped", zap.String("sandbox", sig.SandboxID), zap.String("reason", sig.Reason))
	_ = events.Push(ctx, rdb, events.Event{
		Type:      events.TypeAutoStopped,
		Message:   fmt.Sprintf("Sandbox %s stopped: %s", sig.SandboxID, sig.Reason),
		SandboxID: sig.SandboxID,
	})
}

// sandboxDisposition classifies a sandbox for the stop pipeline.
type sandboxDisposition int

const (
	dispositionActive   sandboxDisposition = iota // exists, not archived (or lookup failed — assume active)
	dispositionArchived                           // terminal: archived
	dispositionGone                               // terminal: definitive 404 — deleted or never existed
)

// classifySandbox distinguishes the three outcomes the stop pipeline cares
// about. A definitive 404 is terminal: preserving the stop marker for a
// deleted sandbox would re-queue it on every restart forever (stop, wait and
// archive all fail on a nonexistent id), paging the operator each time.
// Transient lookup errors classify as active so the preserve-on-failure path
// keeps the retry state. State comparison is case-insensitive to match the
// shutdown path and proxy.
func decideAccount(ctx context.Context, accountRoute bool, dtona *daytona.Client, rdb *redis.Client, id string) (bool, error) {
	if !accountRoute {
		return false, nil
	}
	var acct bool
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(50 * time.Millisecond):
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		acct, err = isAccountRouteSandbox(ctx, dtona, rdb, id)
		if err == nil {
			return acct, nil
		}
	}
	return false, err
}

func isAccountRouteSandbox(ctx context.Context, dtona *daytona.Client, rdb *redis.Client, id string) (bool, error) {
	sb, err := dtona.GetSandbox(ctx, id)
	if err != nil {
		return false, err
	}
	recorded, err := acctusage.NewLedger(rdb).HasRecord(ctx, id)
	if err != nil {
		return false, err
	}
	return billingmode.IsAccountSandbox(sb.Labels, recorded), nil
}

func handleSandboxList(dtona *daytona.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		wallet := c.Query("wallet")
		if wallet == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "wallet required"})
			return
		}
		sandboxes, err := dtona.ListSandboxes(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "upstream error"})
			return
		}
		var filtered []daytona.Sandbox
		for _, s := range sandboxes {
			if !strings.EqualFold(s.Labels["daytona-owner"], wallet) {
				continue
			}
			trimmed := s
			trimmed.Labels = map[string]string{}
			for k, v := range s.Labels {
				trimmed.Labels[k] = v
			}
			delete(trimmed.Labels, "0g-principal")
			delete(trimmed.Labels, "0g-key")
			delete(trimmed.Labels, "0g-order")
			filtered = append(filtered, trimmed)
		}
		if filtered == nil {
			filtered = []daytona.Sandbox{}
		}
		c.JSON(http.StatusOK, filtered)
	}
}

func classifySandbox(ctx context.Context, dtona *daytona.Client, id string) sandboxDisposition {
	s, err := dtona.GetSandbox(ctx, id)
	if err != nil {
		if errors.Is(err, daytona.ErrNotFound) {
			return dispositionGone
		}
		return dispositionActive
	}
	if s != nil && strings.EqualFold(s.State, "archived") {
		return dispositionArchived
	}
	return dispositionActive
}

// daytonaBillable adapts the Daytona client to billing.BillableSandboxes.
// Archived counts as not billable: the container is gone and the user is
// getting no compute, so a session still pointed at one is as wrong as a
// session pointed at nothing. Archived is also the only terminal state
// classifySandbox recognises, so the two agree by construction.
type daytonaBillable struct{ c *daytona.Client }

func (d daytonaBillable) BillableSandboxIDs(ctx context.Context) (map[string]bool, error) {
	list, err := d.c.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(list))
	for _, s := range list {
		if strings.EqualFold(s.State, "archived") {
			continue
		}
		if billingmode.IsAccount(s.Labels) {
			continue
		}
		out[s.ID] = true
	}
	return out, nil
}

// ConfirmGone answers true only for a definitive 404. classifySandbox already
// draws that line — a transient lookup failure classifies as active — so
// deleting billing state rides on the same taxonomy the stop pipeline uses,
// and an unreachable Daytona can never authorise it.
func (d daytonaBillable) ConfirmGone(ctx context.Context, sandboxID string) bool {
	return classifySandbox(ctx, d.c, sandboxID) == dispositionGone
}

type snapshotListSource interface {
	ListSnapshots(ctx context.Context) ([]daytona.Snapshot, error)
}

type snapshotWithImageHash struct {
	daytona.Snapshot
	ImageHash string `json:"image_hash"`
}

func snapshotListHandler(list snapshotListSource, digests *registry.DigestCache[proxy.SnapshotImage]) gin.HandlerFunc {
	return func(c *gin.Context) {
		snaps, err := list.ListSnapshots(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "upstream error"})
			return
		}
		if snaps == nil {
			snaps = []daytona.Snapshot{}
		}
		images := make([]proxy.SnapshotImage, 0, len(snaps))
		for _, s := range snaps {
			if img, ok := proxy.ImageOf(s); ok {
				images = append(images, img)
			}
		}
		hashes := digests.Hashes(c.Request.Context(), images)
		out := make([]snapshotWithImageHash, len(snaps))
		for i, s := range snaps {
			out[i].Snapshot = s
			if img, ok := proxy.ImageOf(s); ok {
				out[i].ImageHash = hashes[img]
			}
		}
		c.JSON(http.StatusOK, out)
	}
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func accountCheckinState(c *acctusage.Checkin) acctusage.CheckinState {
	if c == nil {
		return acctusage.CheckinState{}
	}
	return c.State()
}

func accountInfoObject(a config.AccountConfig, checkin acctusage.CheckinState) gin.H {
	if a.BrokerAppID == "" {
		return nil
	}
	return gin.H{
		"broker_app_id": a.BrokerAppID,
		"payout":        a.Payout,
		"region":        a.Region,
		"checkin": gin.H{
			"state":     checkin.State,
			"note":      checkin.Note,
			"at":        checkin.At,
			"error":     checkin.Error,
			"failed_at": checkin.FailedAt,
		},
		"rate": map[string]int64{
			"cpu_ksec_micros":     a.PriceCPUKSecMicros,
			"mem_gb_ksec_micros":  a.PriceMemGBKSecMicros,
			"disk_gb_kmin_micros": a.PriceDiskGBKMinMicros,
		},
	}
}

// appOwnerReader is the slice of the chain client the owner resolver needs.
type appOwnerReader interface {
	GetAppOwner(ctx context.Context, appId string) (common.Address, error)
}

const (
	// appOwnerTTL is how long a successful owner lookup is trusted. The
	// resolver's value gates ADMIN checks, so the TTL is also the window in
	// which an on-chain ownership transfer has not yet propagated — an
	// ex-owner keeps admin (archive-all, force-stop/delete across tenants)
	// for at most this long. Keep it short.
	appOwnerTTL = 15 * time.Second
	// appOwnerRetryEvery rate-limits probes at the dead RPC during an outage
	// (negative caching) so post-TTL requests don't serialize behind failing
	// fetches under the resolver mutex.
	appOwnerRetryEvery = 5 * time.Second
	// appOwnerStaleCap bounds how long the LAST GOOD value may be served when
	// the RPC is failing. Serving stale keeps a flaky RPC from locking the
	// real owner out mid-incident, but unbounded staleness let a REMOVED
	// owner keep provider-wide destructive admin for as long as the RPC
	// stayed degraded. Past the cap the resolver fails closed for the owner
	// path — static ADMIN_ADDRESSES wallets are unaffected.
	appOwnerStaleCap = 10 * time.Minute
)

// newAppOwnerResolver returns a TTL-cached resolver of the appId's TappRegistry
// owner with bounded stale-serving (see the constants above for the exact
// trust windows — the returned value is an ADMIN identity).
func newAppOwnerResolver(chainReader appOwnerReader, backendAppName string, ttl, staleCap, retryEvery time.Duration, log *zap.Logger) func(ctx context.Context) (string, error) {
	var mu sync.Mutex
	var cached string
	var fetchedAt time.Time
	var lastErr error
	var lastTry time.Time
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if cached != "" && time.Since(fetchedAt) < ttl {
			return cached, nil
		}
		if backendAppName == "" {
			return "", fmt.Errorf("BACKEND_APP_NAME not set")
		}
		// Negative caching: during an RPC outage every post-TTL request would
		// otherwise run its own failing (up to caller-timeout) fetch,
		// serialized under this mutex — every withOwnerOrAdmin route queueing
		// behind a lock draining at one request per timeout. Reuse the last
		// failure for a short window so at most one probe per interval hits
		// the dead RPC; the stale/fail-closed decision below is unchanged.
		if lastErr != nil && time.Since(lastTry) < retryEvery {
			if cached != "" && time.Since(fetchedAt) < staleCap {
				return cached, nil
			}
			return "", lastErr
		}
		owner, err := chainReader.GetAppOwner(ctx, backendAppName)
		lastTry = time.Now()
		lastErr = err
		if err != nil {
			if cached != "" && time.Since(fetchedAt) < staleCap {
				return cached, nil // bounded stale-over-fail-closed
			}
			if cached != "" {
				log.Error("app owner lookup failing beyond stale cap — owner-based admin fails closed until RPC recovers (static ADMIN_ADDRESSES unaffected)",
					zap.Duration("stale_for", time.Since(fetchedAt)), zap.Error(err))
			}
			return "", err
		}
		if owner == (common.Address{}) {
			return "", fmt.Errorf("app %q not registered in TappRegistry", backendAppName)
		}
		cached = strings.ToLower(owner.Hex())
		fetchedAt = time.Now()
		return cached, nil
	}
}
