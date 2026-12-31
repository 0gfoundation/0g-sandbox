package proxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/billing"
	"github.com/0gfoundation/0g-sandbox/internal/billingmode"
	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/events"
	"github.com/0gfoundation/0g-sandbox/internal/grants"
	"github.com/0gfoundation/0g-sandbox/internal/registry"
	"github.com/0gfoundation/0g-sandbox/internal/turns"
	"github.com/0gfoundation/0g-sandbox/internal/usage"
	"github.com/0gfoundation/0g-sandbox/internal/voucher"
)

// overrideHeaders are caller-controlled headers that some frameworks and
// ingresses interpret as path/method/origin overrides. They must never reach
// Daytona alongside the injected admin bearer — the proxy's authorization is
// bound to the path and method IT routed, and any upstream reinterpretation
// would run with admin rights on a request the gates never saw.
var overrideHeaders = []string{
	// Routing / method overrides.
	"X-Original-Url",
	"X-Rewrite-Url",
	"X-Original-Uri",
	"X-Http-Method-Override",
	"X-Http-Method",
	"X-Method-Override",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Forwarded-Port",
	"X-Forwarded-Prefix",
	"X-Forwarded-Path",
	"X-Forwarded-For",
	"X-Real-Ip",
	"Forwarded",
	// Session material foreign to Daytona.
	"Cookie",
	// The caller's OWN auth headers: the proxy consumed them at the gate;
	// forwarding EIP-191 signature triples to Daytona hands valid signed
	// requests to the upstream operator and anyone on that path — widening the
	// replay-capture surface (#92/#93) for zero benefit, Daytona has no use
	// for them.
	"X-Wallet-Address",
	"X-Signed-Message",
	"X-Wallet-Signature",
	// The app caller's own signature triple: consumed by the gate, and a
	// broker-signed request replayed inside the runtime would widen the
	// capture surface exactly as the wallet triple above does.
	"X-App-Id",
	"X-App-Signed-Message",
	"X-App-Signature",
}

// BillingHooks is satisfied by billing.EventHandler.
// Decoupled here so proxy tests can use a mock.
type BillingHooks interface {
	OnCreate(ctx context.Context, sandboxID, ownerAddr string, cpu, memGB int)
	OnStart(ctx context.Context, sandboxID, ownerAddr string, cpu, memGB int)
	OnStop(ctx context.Context, sandboxID string)
	OnDelete(ctx context.Context, sandboxID string)
	OnArchive(ctx context.Context, sandboxID string)
	EnsureSession(ctx context.Context, sandboxID, ownerAddr string)
}

// BalanceChecker looks up the on-chain balance for a user with a specific provider.
// A nil implementation disables the balance pre-check on create.
type BalanceChecker interface {
	GetBalance(ctx context.Context, user, provider common.Address) (*big.Int, error)
}

// AckChecker checks whether a user has acknowledged the TEE signer.
// A nil implementation disables the acknowledgement pre-check on start.
type AckChecker interface {
	IsAcknowledged(ctx context.Context, addr common.Address) (bool, error)
}

// EventFetcher retrieves on-chain VoucherSettled events.
// sinceTimestamp is a Unix timestamp (seconds); 0 = all history.
// page/pageSize control pagination (0-indexed, newest-first); pageSize=0 returns all.
// Returns events, total count, current block number, and any error.
type EventFetcher interface {
	GetVoucherEvents(ctx context.Context, sinceTimestamp uint64, page, pageSize int) ([]chain.VoucherEvent, int, uint64, error)
}

// Handler wires up all proxy routes onto a Gin engine.
type Handler struct {
	dtona               *daytona.Client
	billing             BillingHooks
	rp                  *httputil.ReverseProxy
	balCheck            BalanceChecker // nil = no check
	ackCheck            AckChecker     // nil = no check
	eventFetcher        EventFetcher   // nil = events endpoint disabled
	eventsTurn          turns.Turns
	createFee           *big.Int // charged once on sandbox create
	pricePerCPUPerSec   *big.Int // per CPU core per second
	pricePerMemGBPerSec *big.Int // per GB memory per second
	voucherIntervalSec  int64
	providerAddress     string   // on-chain settlement identity; used by broker client and balance lookups
	adminAddresses      []string // operator wallets allowed to call admin-only endpoints (lowercased hex)
	sshGatewayHost      string   // if set, replaces localhost in SSH commands
	computePricePerSec  *big.Int
	rdb                 *redis.Client
	Grants              *grants.Store
	sealKey             *ecdsa.PrivateKey // stable KMS app signer; nil = sealed containers disabled
	broker              *brokerClient     // nil = broker integration disabled
	log                 *zap.Logger

	// SealedOnly, when true, rejects every create-sandbox request that
	// doesn't carry "sealed": true. Set by cmd/billing from Server.SealedOnly
	// config (env SEALED_ONLY=true). Off by default — providers serve both
	// sealed and unsealed workloads unless explicitly opted in.
	SealedOnly bool

	// AppOwner resolves the appId's current TappRegistry owner (lowercased
	// hex). Set by cmd/billing as a TTL-cached chain lookup on
	// getAppInfo(BACKEND_APP_NAME).owner. The owner is ALWAYS an admin on
	// top of adminAddresses — resolved live so it can never drift from the
	// on-chain truth. nil (tests, mock setups) = static admin list only.
	AppOwner func(ctx context.Context) (string, error)
	// AppAdmin authenticates the stable app signer of a configured attestor
	// appId, with current registration-instance checks. It does not authorize
	// arbitrary node signers or change the owner-only workload routes.
	AppAdmin func(ctx context.Context, wallet string) (bool, error)
	// SealIssuer authenticates this provider's current app instance on each
	// sealed create. No issuer scope is accepted from the create request.
	SealIssuer func(ctx context.Context) (SealIssuer, error)

	Account *AccountRoute
	// Usage serves GET /api/sandbox/:id/usage and hears of owner starts. nil
	// (RUNNER_API_URL unset, tests) = the route answers 503.
	Usage UsageTracker
}

// UsageTracker is usage.Monitor as the proxy uses it.
type UsageTracker interface {
	// Report builds a sandbox's usage report.
	Report(ctx context.Context, sandboxID string, requestedDiskGiB int) usage.Report
	// OnStarted is called after the owner starts a sandbox: one stopped for
	// its disk size then gets its grace period to delete files.
	OnStarted(ctx context.Context, sandboxID string)
	// AdmitCreate returns an error while the provider's shared disk is too
	// full for a new sandbox.
	AdmitCreate() error
}

func NewHandler(dtona *daytona.Client, bh BillingHooks, balCheck BalanceChecker, ackCheck AckChecker, eventFetcher EventFetcher, createFee, pricePerCPUPerSec, pricePerMemGBPerSec, computePricePerSec *big.Int, providerAddress string, adminAddresses []string, sshGatewayHost string, rdb *redis.Client, log *zap.Logger, brokerURL string, providerKey, sealKey *ecdsa.PrivateKey, voucherIntervalSec int64) *Handler {
	target, _ := url.Parse(dtona.BaseURL())
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = &roomTransport{next: http.DefaultTransport, runtime: dtona}

	// Inject admin key on every forwarded request
	orig := rp.Director
	rp.Director = func(req *http.Request) {
		orig(req)
		// Scrub caller-controlled routing / method-override headers BEFORE the
		// admin bearer goes on. The proxy's owner gates bind to the path+method
		// it routed; frameworks and ingresses that honor these headers would
		// reinterpret the request upstream (different path, different method)
		// under admin credentials — e.g. a gated POST /api/sandbox rewritten
		// into DELETE /api/sandbox/<victim> or PUT .../labels. Whether the
		// pinned Daytona honors them is off-repo behavior; the proxy must not
		// forward them regardless.
		for _, h := range overrideHeaders {
			req.Header.Del(h)
		}
		req.Header.Set("Authorization", "Bearer "+dtona.AdminKey())
		// Force an uncompressed (or transport-managed) upstream body: if the
		// CALLER's Accept-Encoding survives, Go's transport passes Daytona's
		// compressed bytes through untouched and the seal-key scrub in
		// ModifyResponse scans gzip data it cannot match — the caller then
		// decompresses the key client-side. With the header removed the
		// transport either gets identity or negotiates gzip itself, which it
		// transparently decompresses BEFORE ModifyResponse runs.
		req.Header.Del("Accept-Encoding")
		req.Host = target.Host
	}

	// Strip CORS headers from the upstream response so they are not duplicated
	// on top of the headers already set by gin's CORS middleware.
	// httputil.ReverseProxy uses Add() when copying upstream headers, which
	// would result in Access-Control-Allow-Origin: ["*", "*"] — browsers
	// reject responses with duplicate ACAO headers as a CORS error.
	rp.ModifyResponse = func(resp *http.Response) error {
		resp.Header.Del("Access-Control-Allow-Origin")
		resp.Header.Del("Access-Control-Allow-Methods")
		resp.Header.Del("Access-Control-Allow-Headers")

		if err := sayNoRoom(resp); err != nil {
			return err
		}

		// Scrub the sealed-container private key from forwarded JSON bodies.
		// InjectSeal puts SANDBOX_SEAL_KEY into the container's env map, and
		// endpoints that forward Daytona's sandbox object verbatim (GET
		// /sandbox/:id, PUT /sandbox/:id/labels, the catch-all) hand that env
		// straight back to the caller — the owner of a sealed sandbox could
		// read its signing key with one authenticated GET. The strip in
		// handleCreate only covers the create response; scrubbing here covers
		// every forwarded response, present and future. JSON only: streaming
		// bodies (SSE toolbox logs) must not be buffered, and no answer of the
		// toolbox is: a sealed sandbox, the only one with a key, has none.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.Contains(resp.Header.Get("Content-Type"), "json") &&
			!strings.HasPrefix(resp.Request.URL.Path, "/api/toolbox/") {
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return err
			}
			scrubbed := scrubSealKeyFromBody(body)
			resp.Body = io.NopCloser(bytes.NewReader(scrubbed))
			resp.ContentLength = int64(len(scrubbed))
			resp.Header.Set("Content-Length", strconv.Itoa(len(scrubbed)))
		}
		return nil
	}

	var broker *brokerClient
	if brokerURL != "" && providerKey != nil {
		broker = newBrokerClient(brokerURL, providerKey, providerAddress, voucherIntervalSec, log)
	}
	admins := make([]string, 0, len(adminAddresses))
	for _, a := range adminAddresses {
		a = strings.TrimSpace(a)
		if a != "" {
			admins = append(admins, strings.ToLower(a))
		}
	}
	return &Handler{dtona: dtona, billing: bh, rp: rp, balCheck: balCheck, ackCheck: ackCheck, eventFetcher: eventFetcher, createFee: createFee, pricePerCPUPerSec: pricePerCPUPerSec, pricePerMemGBPerSec: pricePerMemGBPerSec, voucherIntervalSec: voucherIntervalSec, computePricePerSec: computePricePerSec, providerAddress: providerAddress, adminAddresses: admins, sshGatewayHost: sshGatewayHost, rdb: rdb, sealKey: sealKey, broker: broker, log: log}
}

// IsAdmin is the exported admin check for routes registered outside this
// handler (cmd/billing's registry/queue/session endpoints) — one source of
// truth for "who is an operator".
func (h *Handler) IsAdmin(wallet string) bool { return h.isAdmin(wallet) }

// isAdmin reports whether wallet may call operator-only endpoints: either in
// the configured ADMIN_ADDRESSES list, or the appId's current TappRegistry
// owner (resolved live via AppOwner, case-insensitive).
func (h *Handler) isAdmin(wallet string) bool {
	if wallet == "" {
		return false
	}
	target := strings.ToLower(wallet)
	for _, a := range h.adminAddresses {
		if a == target {
			return true
		}
	}
	if h.AppOwner != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if owner, err := h.AppOwner(ctx); err == nil && owner == target {
			return true
		} else if err != nil {
			h.log.Warn("isAdmin: app owner lookup failed", zap.Error(err))
		}
	}
	if h.AppAdmin != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		allowed, err := h.AppAdmin(ctx, target)
		cancel()
		if err == nil && allowed {
			return true
		}
		if err != nil {
			h.log.Warn("isAdmin: attestor identity lookup failed", zap.Error(err))
		}
	}

	return false
}

// BrokerDeregister removes a sandbox from broker monitoring. No-op if broker is disabled.
func (h *Handler) BrokerDeregister(ctx context.Context, sandboxID string) {
	if h.broker == nil {
		return
	}
	if h.isAccountSandbox(ctx, sandboxID) {
		return
	}
	if err := h.broker.deregisterSession(ctx, sandboxID); err != nil {
		h.log.Warn("broker deregister (archive)", zap.String("id", sandboxID), zap.Error(err))
	}
}

func (h *Handler) isAccountSandbox(ctx context.Context, sandboxID string) bool {
	sb, err := h.dtona.GetSandbox(ctx, sandboxID)
	if err != nil {
		return false
	}
	recorded := false
	if h.Account != nil {
		if recorded, err = h.Account.Ledger.HasRecord(ctx, sandboxID); err != nil {
			h.log.Warn("account ledger unreadable; the labels decide", zap.String("id", sandboxID), zap.Error(err))
		}
	}
	return billingmode.IsAccountSandbox(sb.Labels, recorded)
}

// Register mounts all routes. authMiddleware should already be applied to the group.
//
// Route structure:
//   - Static routes without sub-actions are registered normally.
//   - All /sandbox/:id/* routes go through a single catch-all handler to avoid
//     Gin's restriction on mixing static segments and wildcard catch-alls.
func (h *Handler) Register(rg *gin.RouterGroup) {
	// The traversal guard ships WITH the package: every engine that mounts
	// these routes gets it, not just binaries that remember the engine-wide
	// mount (authorization binds to :id while the raw path is forwarded as
	// admin — see PathTraversalGuard).
	rg.Use(PathTraversalGuard())
	rg.Use(AppRouteGate())
	rg.POST("/grants", h.handleGrantCreate)
	rg.GET("/grants", h.handleGrantList)
	rg.DELETE("/grants/:grantee", h.handleGrantRevoke)

	// ── Create sandbox ─────────────────────────────────────────────────────
	rg.POST("/sandbox", h.handleCreate)

	// ── Balance: the caller's spendable balance as the gates see it ───────
	rg.GET("/balance", h.handleBalance)

	// ── List / paginated (filter by owner) ────────────────────────────────
	rg.GET("/sandbox", h.handleList)
	rg.GET("/sandbox/paginated", h.handleList)
	rg.GET("/volumes", h.handleVolumesList)
	rg.POST("/snapshots", h.handleSnapshotCreate)
	rg.DELETE("/snapshots/:id", h.handleSnapshotDelete)

	// ── DELETE /sandbox/:id (no action suffix, safe to register separately) ─
	rg.DELETE("/sandbox/:id", h.withAppFallback(h.withOwnerOrAdmin(h.handleDelete), h.accountDelete))

	// ── Catch-all for /sandbox/:id/<action> ────────────────────────────────
	// Blocked (autostop/autoarchive), lifecycle hooks, label protection, and
	// transparent forwarding are all dispatched here to keep Gin happy.
	rg.Any("/sandbox/:id/*action", h.handleCatchAll)

	// ── GET /sandbox/:id (no wildcard suffix) ─────────────────────────────
	rg.GET("/sandbox/:id", h.withAppFallback(h.withOwnerOrAdmin(h.forward), h.accountGet))

	// ── Toolbox API (/api/toolbox/:id/*) — owner check + sealed check + transparent forward
	rg.Any("/toolbox/:id/*action", h.withAppFallback(h.withOwnerNotSealed(h.forward), h.accountToolbox))

	// ── Admin-only: archive all running sandboxes (pre-deploy) ─────────────
	rg.POST("/archive-all", h.handleArchiveAll)

	// ── Admin-only: list all billing sessions ──────────────────────────────
	rg.GET("/sessions", h.handleSessions)

	// ── Admin-only: close one orphan billing session ───────────────────────
	rg.DELETE("/sessions/:id", h.handleCloseSession)

	// ── Admin-only: local Redis billing audit log (created/stopped/auto_stopped/settled) ──
	rg.GET("/audit-log", h.handleAuditLog)

	rg.GET("/account/orders", h.accountOrdersList)
	rg.POST("/account/orders/:order_id/retire", h.accountOrderRetire)
}

// RegisterPublic mounts endpoints that don't need wallet auth — typically
// reads of on-chain data that anyone could query via RPC. Keeps them out of
// the auth.Middleware-protected group so dashboards/explorers can hit them
// without a signed request.
func (h *Handler) RegisterPublic(rg *gin.RouterGroup) {
	rg.Use(PathTraversalGuard())
	// On-chain VoucherSettled events. Anyone can derive the same data from
	// the public RPC + contract address; no value in gating it.
	rg.GET("/events", h.handleEvents)
	rg.GET("/grants/:owner/:grantee", h.handleGrantLookup)
}

// refuseOnBehalfOf answers an app that orders for another key. A broker takes such
// a request; here the caller itself would be billed for it.
func refuseOnBehalfOf(c *gin.Context) bool {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err == nil && !query.Has("on_behalf_of") {
		return false
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": "bad_request", "field": "on_behalf_of"})
	return true
}

// ── Create ─────────────────────────────────────────────────────────────────

func (h *Handler) handleCreate(c *gin.Context) {
	if isAppRequest(c) {
		if h.Account == nil {
			c.JSON(http.StatusForbidden, gin.H{"error": "account route not configured"})
			return
		}
		h.accountCreate(c)
		return
	}
	if refuseOnBehalfOf(c) {
		return
	}
	wallet := c.GetString("wallet_address")

	// Read body early so we can extract cpu/mem for the broker top-up call
	// and then pass the (possibly modified) body to InjectOwner.
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "read body"})
		return
	}
	// Snapshot-only policy: reject custom cpu/memory/disk/gpu/image so the
	// billed spec always equals the provisioned one (#73/#77). Runs before any
	// balance reservation or Daytona call.
	if err := requireSnapshotCreate(body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// The request's own faults and this provider's sealing setup, likewise
	// before any reservation or Daytona call: a rejection here has nothing to
	// release.
	sealed := extractSealed(body)
	if err := ValidatePublicPorts(body, sealed); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !sealed && h.SealedOnly {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "this provider only accepts sealed sandboxes; set \"sealed\": true in the create request",
		})
		return
	}
	if sealed && h.sealKey == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "sealed containers not available: KMS app signer not configured"})
		return
	}
	if sealed && h.SealIssuer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sealed issuer authentication not configured"})
		return
	}
	// A provider whose shared disk is nearly full takes no new sandboxes; the
	// ones it has keep running and can still be started. Before any balance
	// reservation or Daytona call.
	if h.Usage != nil {
		if err := h.Usage.AdmitCreate(); err != nil {
			h.log.Warn("create refused", zap.String("wallet", wallet), zap.Error(err))
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "this provider's disk is nearly full and it is not taking new sandboxes; try again later or use another provider"})
			return
		}
	}
	// Snapshot-only policy guarantees no custom cpu/memory in the body, so the
	// snapshot record is the ONLY billing spec source. Look it up and FAIL
	// CLOSED when billing is on: a transient GetSnapshot error must not admit
	// on createFee alone while Daytona provisions the snapshot's real spec
	// (that reopens #77). This matches the sealed path, which already fails
	// closed on a snapshot-resolution error. Best-effort only when billing is
	// disabled (balCheck nil, e.g. unit tests that don't exercise the gate).
	reqCPU, reqMemGB := 0, 0
	snapName := extractSnapshotName(body)
	snap, snapErr := h.dtona.GetSnapshot(c.Request.Context(), snapName)
	switch {
	case snapErr == nil && snap != nil:
		reqCPU, reqMemGB = snap.CPU, snap.Mem
	case h.balCheck == nil:
		// Billing disabled — spec is not needed; best-effort, don't block.
	case snapErr != nil:
		// Transient lookup failure: fail closed, do NOT admit on createFee
		// alone while Daytona provisions the real spec (reopens #77). Mirrors
		// the sealed path, which already fails closed on snapshot resolution.
		h.log.Error("create: snapshot spec lookup failed; failing closed to protect billing",
			zap.String("snapshot", snapName), zap.Error(snapErr))
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not resolve snapshot spec for billing"})
		return
	default: // snap == nil: snapshot not found
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("snapshot %q not found", snapName)})
		return
	}

	// Pre-check: reject if user has not acknowledged the TEE signer.
	if h.ackCheck != nil {
		acked, err := h.ackCheck.IsAcknowledged(c.Request.Context(), common.HexToAddress(wallet))
		if err != nil {
			h.log.Error("ack check", zap.String("wallet", wallet), zap.Error(err))
			c.JSON(http.StatusBadGateway, gin.H{"error": "acknowledgement check failed"})
			return
		}
		if !acked {
			c.JSON(http.StatusPaymentRequired, gin.H{"error": "TEE signer not acknowledged"})
			return
		}
	}

	// Pre-check: reject if on-chain balance is below the minimum required.
	// create requires createFee + one voucher interval of compute for the requested spec.
	// available = chainBalance - reserved prevents concurrent requests from double-spending.
	var createRequired *big.Int
	createReserved := false
	if h.balCheck != nil {
		createRequired = new(big.Int).Add(h.createFee, h.intervalCost(reqCPU, reqMemGB))
		held, pending := h.outstandingDebt(c.Request.Context(), wallet)
		heldDebt := new(big.Int).Add(held, pending)
		balance, err := h.balCheck.GetBalance(c.Request.Context(), common.HexToAddress(wallet), common.HexToAddress(h.providerAddress))
		if err != nil {
			h.log.Error("balance check", zap.String("wallet", wallet), zap.Error(err))
			c.JSON(http.StatusBadGateway, gin.H{"error": "balance check failed"})
			return
		}
		// Reserve FIRST, judge against the post-increment total, roll back on
		// failure. Check-then-reserve had a TOCTOU window: N concurrent creates
		// all read the pre-reservation total, all passed, and N sandboxes
		// started on a balance that covered one (#74). The INCRBY inside
		// Reserve is the serialization point — under any interleaving, request
		// k sees k×required reserved and judges accordingly. TTL is a safety
		// net: if the process crashes before OnCreate fires, the reservation
		// auto-expires after 2 voucher intervals.
		ttl := time.Duration(h.voucherIntervalSec*2) * time.Second
		totalReserved, rerr := billing.Reserve(c.Request.Context(), h.rdb, wallet, h.providerAddress, createRequired, ttl)
		if rerr != nil {
			// Redis unavailable: fall back to the advisory (racy) check rather
			// than blocking all creates — billing is degraded anyway and the
			// debt ledger still catches overspend after the fact.
			h.log.Warn("balance reservation failed; advisory check only", zap.String("wallet", wallet), zap.Error(rerr))
			totalReserved = new(big.Int).Add(billing.GetReserved(c.Request.Context(), h.rdb, wallet, h.providerAddress), createRequired)
		} else {
			createReserved = true
		}
		// shortfall = balance − heldDebt − totalReserved (totalReserved already
		// includes THIS request); negative → cannot afford.
		shortfall := new(big.Int).Sub(new(big.Int).Sub(balance, heldDebt), totalReserved)
		if shortfall.Sign() < 0 && h.broker != nil {
			// Ask the broker to top up the user's balance (funding-only call:
			// sandbox_id="" means no monitoring session is registered yet).
			if berr := h.broker.registerSession(c.Request.Context(), "", wallet, int64(reqCPU), int64(reqMemGB)); berr != nil {
				h.log.Warn("broker pre-create fund", zap.String("wallet", wallet), zap.Error(berr))
			} else {
				// Re-read balance after top-up (the reservation stays put).
				balance, err = h.balCheck.GetBalance(c.Request.Context(), common.HexToAddress(wallet), common.HexToAddress(h.providerAddress))
				if err != nil {
					if createReserved {
						billing.Release(c.Request.Context(), h.rdb, wallet, h.providerAddress, createRequired)
					}
					h.log.Error("balance re-check", zap.String("wallet", wallet), zap.Error(err))
					c.JSON(http.StatusBadGateway, gin.H{"error": "balance check failed"})
					return
				}
				shortfall = new(big.Int).Sub(new(big.Int).Sub(balance, heldDebt), totalReserved)
			}
		}
		if shortfall.Sign() < 0 {
			if createReserved {
				billing.Release(c.Request.Context(), h.rdb, wallet, h.providerAddress, createRequired)
				createReserved = false
			}
			// Spendable BEFORE this request's own reservation, floored at 0.
			display := new(big.Int).Add(shortfall, createRequired)
			if display.Sign() < 0 {
				display = new(big.Int)
			}
			c.JSON(http.StatusPaymentRequired, gin.H{
				"error":              "insufficient balance",
				"available":          display.String(),
				"required":           createRequired.String(),
				"outstanding_debt":   held.String(),    // parked debt — must be topped up
				"pending_settlement": pending.String(), // queued usage — charged on next settle
			})
			return
		}
	}

	// An issuer refusal must release only this request's reservation. The
	// caller may already be cancelled; cleanup has its own bounded context and
	// Redis I/O timeout. Clearing the flag first makes this cleanup idempotent.
	releaseRejectedSeal := func() {
		if !createReserved {
			return
		}
		createReserved = false
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 2*time.Second)
		defer cancel()
		billing.Release(ctx, h.rdb.WithTimeout(2*time.Second), wallet, h.providerAddress, createRequired)
	}

	// Sealed containers: resolve image hash and inject the container
	// certificate + keypair before forwarding to Daytona.
	var imageHash, snapshotID string
	if sealed {
		src, err := h.resolveImageRef(c.Request.Context(), body)
		if err != nil {
			releaseRejectedSeal()
			if errors.Is(err, errSnapshotOverridesImage) {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": "sealed containers require an image or snapshot: " + err.Error()})
			return
		}
		snapshotID = src.snapshotID
		imageRef := src.image
		// The billed spec came from GET /api/snapshots/<name>, which resolves
		// ids before names. It must be the record the certificate covers.
		if snapshotID != "" && snap != nil && snap.ID != snapshotID {
			releaseRejectedSeal()
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("snapshot %q matches more than one snapshot record", snapName)})
			return
		}
		imageHash, err = registry.GetDigest(c.Request.Context(), imageRef)
		if err != nil {
			releaseRejectedSeal()
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":  "sealed containers require the image to be present in the registry",
				"detail": err.Error(),
			})
			return
		}
		if snapshotID != "" {
			if status, err := checkSnapshotRunsImage(c.Request.Context(), src, imageHash); err != nil {
				releaseRejectedSeal()
				if status == http.StatusBadRequest {
					c.JSON(status, gin.H{"error": err.Error()})
				} else {
					c.JSON(status, gin.H{
						"error":  "sealed containers require the snapshot's images to be readable",
						"detail": err.Error(),
					})
				}
				return
			}
		}
		// Pin the forwarded image to the attested digest. The attestation is
		// signed over imageHash, but a mutable TAG forwarded to Daytona can be
		// re-pointed between resolution and the runner's pull — the container
		// would then run code the attestation never covered (attestation-
		// identity forgery; the whole sealed trust chain gates on this digest).
		// Rewriting to repo@sha256:<digest> makes the pulled image byte-
		// identical to the attested one by content addressing.
		//
		// Snapshot creates are not rewritten: Daytona resolves the snapshot
		// internally (rewriting to an image would drop the snapshot's resource
		// defaults), its image names here are content-addressed already, and
		// re-tagging would require push access to the internal registry, which
		// tenants cannot reach.
		if hasDirectImage(body) {
			pinned, perr := registry.PinRef(imageRef, imageHash)
			if perr != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid image reference"})
				return
			}
			body, err = rewriteImage(body, pinned)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
				return
			}
		}
	}

	modified, err := InjectOwner(body, wallet)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	// Forward the certified snapshot record by id, so Daytona cannot resolve
	// the name to another record. The 0g-image label keeps the name.
	if snapshotID != "" {
		modified, err = setCreateField(modified, "snapshot", snapshotID)
		if err != nil {
			releaseRejectedSeal()
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
	}

	if sealed {
		// Resolve immediately before signing, after potentially slow image
		// resolution. A failed lookup never creates a new sealed workload.
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		issuer, issuerErr := h.SealIssuer(ctx)
		ctxErr := ctx.Err()
		cancel()
		if issuerErr != nil || ctxErr != nil {
			releaseRejectedSeal()
			h.log.Warn("sealed issuer authentication failed", zap.Error(issuerErr), zap.Error(ctxErr))
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sealed issuer authentication unavailable"})
			return
		}
		modified, err = InjectSeal(modified, h.sealKey, imageHash, issuer)
		if err != nil {
			releaseRejectedSeal()
			if strings.HasPrefix(err.Error(), "seal_id must be") || errors.Is(err, ErrCallerEnvKey) {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			h.log.Error("InjectSeal failed", zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "seal initialization failed"})
			return
		}
	}

	c.Request.Body = io.NopCloser(bytes.NewReader(modified))
	c.Request.ContentLength = int64(len(modified))

	// Detach the upstream request from the client context so that Daytona
	// continues creating the sandbox even if the browser disconnects before
	// the response arrives (creation can take 30-90 s on first image pull).
	// Without this, a client disconnect cancels the Daytona request and the
	// proxy returns 502 even though the sandbox may have been created.
	detachedReq := c.Request.Clone(withoutItsCaller(c.Request.Context()))

	// Use a plain httptest.Recorder to buffer the upstream response so we
	// can extract the sandbox ID without wrapping gin.ResponseWriter
	// (which causes http.CloseNotifier interface issues in tests).
	upstream := httptest.NewRecorder()
	h.rp.ServeHTTP(upstream, detachedReq)

	// Compute the final response body first so we can set Content-Length to match.
	// For sealed containers, strip SANDBOX_SEAL_KEY — the private key must never
	// leave the enclave, and stripping shortens the body so the upstream
	// Content-Length header must not be forwarded verbatim.
	result := upstream.Result()
	respBytes := upstream.Body.Bytes()
	if sealed && result.StatusCode >= 200 && result.StatusCode < 300 {
		if stripped, err := stripSealKey(respBytes); err == nil {
			respBytes = stripped
		}
	}

	// publicPorts round-trip check: a stock Daytona API silently strips the
	// field (whitelist validation), which would hand the user an unrestricted
	// sandbox while they believe ports are locked down. Fail the create loudly
	// instead, and stop the orphan so it doesn't run unbilled.
	if _, requestedPorts, _ := parsePublicPorts(body); requestedPorts && result.StatusCode >= 200 && result.StatusCode < 300 {
		decorated, supported, derr := decoratePublicPorts(respBytes)
		if derr == nil && !supported {
			id := extractID(respBytes)
			if id != "" {
				ctx := context.WithoutCancel(c.Request.Context())
				go func() {
					if serr := h.dtona.StopSandbox(ctx, id); serr != nil {
						h.log.Error("stop sandbox after unsupported publicPorts", zap.String("id", id), zap.Error(serr))
					}
				}()
			}
			h.log.Error("publicPorts requested but Daytona backend dropped the field — fork images not deployed?", zap.String("id", id))
			c.JSON(http.StatusBadGateway, gin.H{
				"error": "publicPorts is not supported by this provider's Daytona backend; the sandbox was not started",
			})
			return
		}
		if derr == nil {
			respBytes = decorated
		}
	}
	for k, vs := range result.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue // recomputed below from actual body length
		}
		for _, v := range vs {
			c.Writer.Header().Add(k, v)
		}
	}
	c.Writer.Header().Set("Content-Length", strconv.Itoa(len(respBytes)))
	c.Writer.WriteHeader(result.StatusCode)
	c.Writer.Write(respBytes) //nolint:errcheck

	if result.StatusCode >= 200 && result.StatusCode < 300 {
		if id := extractID(upstream.Body.Bytes()); id != "" {
			// Bill the provisioned spec: prefer what Daytona reports in the
			// create response (the actual provisioned truth), and fall back to
			// the gate-resolved snapshot spec when the response omits it.
			// Depending on the response echo ALONE was the bug — if Daytona
			// stops echoing cpu/mem the session would open at 0 rate and #77
			// returns silently; the gate-resolved fallback prevents that. Under
			// snapshot-only the two agree, and #116's clamped release makes any
			// residual reserve/release asymmetry harmless.
			cpu, memGB := reqCPU, reqMemGB
			if rc, rm := extractResources(upstream.Body.Bytes()); rc != 0 || rm != 0 {
				cpu, memGB = rc, rm
			}
			ctx := context.WithoutCancel(c.Request.Context())
			go func() {
				// Register the real sandbox ID with the broker for ongoing
				// balance monitoring.
				if h.broker != nil {
					if berr := h.broker.registerSession(ctx, id, wallet, int64(cpu), int64(memGB)); berr != nil {
						h.log.Warn("broker post-create register", zap.String("id", id), zap.Error(berr))
					}
				}
				h.billing.OnCreate(ctx, id, wallet, cpu, memGB)
				// OnCreate enqueues vouchers; reservation released there.
			}()
		} else if createReserved {
			// 2xx but no sandbox ID extracted — release reservation immediately.
			billing.Release(c.Request.Context(), h.rdb, wallet, h.providerAddress, createRequired)
		}
	} else if createReserved {
		// Daytona returned an error — release reservation immediately.
		billing.Release(c.Request.Context(), h.rdb, wallet, h.providerAddress, createRequired)
	}
}

// ── Lifecycle ───────────────────────────────────────────────────────────────
// For these endpoints we only need the status code; write directly to c.Writer
// and read c.Writer.Status() afterwards.

func (h *Handler) handleStart(c *gin.Context) {
	id := c.Param("id")
	wallet := c.GetString("wallet_address")

	// Pre-check: reject if user has not acknowledged the TEE signer.
	if h.ackCheck != nil {
		acked, err := h.ackCheck.IsAcknowledged(c.Request.Context(), common.HexToAddress(wallet))
		if err != nil {
			h.log.Error("ack check", zap.String("wallet", wallet), zap.Error(err))
			c.JSON(http.StatusBadGateway, gin.H{"error": "acknowledgement check failed"})
			return
		}
		if !acked {
			c.JSON(http.StatusPaymentRequired, gin.H{"error": "TEE signer not acknowledged"})
			return
		}
	}

	// Fetch sandbox spec once; used for both broker registration and balance check.
	cpu, memGB := 0, 0
	asleep := false
	if sb, err := h.dtona.GetSandbox(c.Request.Context(), id); err == nil {
		if billingmode.IsAccount(sb.Labels) {
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		cpu, memGB = sb.CPU, sb.Memory
		asleep = !sb.MayRun()
	}

	// A start against an ALREADY-OPEN billing session (create-then-start with
	// no stop in between) is a billing no-op: OnStart returns early and emits
	// no voucher. Skip the whole reserve/gate then — taking a reservation here
	// would leak for its TTL, since OnStart's release only runs when it opens a
	// session (review #116 F1). Redis error → treat as absent and gate as
	// usual (safe direction).
	//
	// A stop closes the session. One that is open for a sandbox asleep was left
	// by a machine restart or a container that ended by itself. Its paid period
	// still counts; after that a start is one like any other: gated here, and
	// OnStart charges the period that begins.
	sessionOpen, paid := false, false
	if existing, gerr := billing.GetSession(c.Request.Context(), h.rdb, id); gerr == nil && existing != nil {
		sessionOpen, paid = true, true
		if now := time.Now().Unix(); asleep && existing.NextVoucherAt <= now {
			paid = false
			// Its clock stood still: without this the next tick would charge
			// the whole time it did not run.
			if err := billing.SkipUntil(c.Request.Context(), h.rdb, id, now); err != nil {
				h.log.Error("start: move the billing clock of a sandbox that did not run", zap.String("id", id), zap.Error(err))
			}
		}
	}

	// Pre-check: reject if on-chain balance is below one voucher interval for this sandbox's spec.
	// If insufficient and broker is configured, request a top-up and wait for it to land.
	// available = chainBalance - reserved prevents concurrent requests from double-spending.
	var startRequired *big.Int
	startReserved := false
	if h.balCheck != nil && !paid {
		startRequired = h.intervalCost(cpu, memGB)
		held, pending := h.outstandingDebt(c.Request.Context(), wallet)
		heldDebt := new(big.Int).Add(held, pending)
		balance, err := h.balCheck.GetBalance(c.Request.Context(), common.HexToAddress(wallet), common.HexToAddress(h.providerAddress))
		if err != nil {
			h.log.Error("balance check (start)", zap.String("wallet", wallet), zap.Error(err))
			c.JSON(http.StatusBadGateway, gin.H{"error": "balance check failed"})
			return
		}
		// Reserve-first, same TOCTOU shape as the create gate (#74): judge
		// against the post-increment total, roll back the reservation on
		// rejection.
		ttl := time.Duration(h.voucherIntervalSec*2) * time.Second
		totalReserved, rerr := billing.Reserve(c.Request.Context(), h.rdb, wallet, h.providerAddress, startRequired, ttl)
		if rerr != nil {
			h.log.Warn("balance reservation failed; advisory check only", zap.String("wallet", wallet), zap.Error(rerr))
			totalReserved = new(big.Int).Add(billing.GetReserved(c.Request.Context(), h.rdb, wallet, h.providerAddress), startRequired)
		} else {
			startReserved = true
		}
		shortfall := new(big.Int).Sub(new(big.Int).Sub(balance, heldDebt), totalReserved)
		if shortfall.Sign() < 0 && h.broker != nil {
			if berr := h.broker.registerSession(c.Request.Context(), id, wallet, int64(cpu), int64(memGB)); berr != nil {
				h.log.Warn("broker pre-start fund", zap.String("id", id), zap.Error(berr))
			} else {
				// Re-check balance after broker waited for deposit.
				balance, err = h.balCheck.GetBalance(c.Request.Context(), common.HexToAddress(wallet), common.HexToAddress(h.providerAddress))
				if err != nil {
					if startReserved {
						billing.Release(c.Request.Context(), h.rdb, wallet, h.providerAddress, startRequired)
					}
					h.log.Error("balance re-check (start)", zap.String("wallet", wallet), zap.Error(err))
					c.JSON(http.StatusBadGateway, gin.H{"error": "balance check failed"})
					return
				}
				shortfall = new(big.Int).Sub(new(big.Int).Sub(balance, heldDebt), totalReserved)
			}
		} else if h.broker != nil {
			// Balance sufficient: register for monitoring only (non-blocking).
			go h.broker.registerSession(context.WithoutCancel(c.Request.Context()), id, wallet, int64(cpu), int64(memGB))
		}
		if shortfall.Sign() < 0 {
			if startReserved {
				billing.Release(c.Request.Context(), h.rdb, wallet, h.providerAddress, startRequired)
				startReserved = false
			}
			display := new(big.Int).Add(shortfall, startRequired)
			if display.Sign() < 0 {
				display = new(big.Int)
			}
			c.JSON(http.StatusPaymentRequired, gin.H{
				"error":              "insufficient balance",
				"available":          display.String(),
				"required":           startRequired.String(),
				"outstanding_debt":   held.String(),    // parked debt — must be topped up
				"pending_settlement": pending.String(), // queued usage — charged on next settle
			})
			return
		}
	}

	goesOn, done := context.WithTimeout(withoutItsCaller(c.Request.Context()), startAnswersWithin)
	defer done()
	h.forwardWhole(c, c.Request.Clone(goesOn))
	if c.Writer.Status() >= 200 && c.Writer.Status() < 300 {
		ctx := context.WithoutCancel(c.Request.Context())
		go func() {
			cpu, memGB, sandboxID := 0, 0, id
			if sb, err := h.dtona.GetSandbox(ctx, id); err == nil {
				cpu, memGB = sb.CPU, sb.Memory
				if sb.ID != "" {
					sandboxID = sb.ID // :id may be a name; usage records are by ID
				}
			}
			h.billing.OnStart(ctx, id, wallet, cpu, memGB)
			// OnStart enqueues voucher; reservation released there when it
			// opened the session.
			if startReserved && sessionOpen {
				billing.Release(ctx, h.rdb, wallet, h.providerAddress, startRequired)
			}
			if h.Usage != nil {
				h.Usage.OnStarted(ctx, sandboxID)
			}
		}()
	} else if startReserved {
		billing.Release(c.Request.Context(), h.rdb, wallet, h.providerAddress, startRequired)
	}
}

func (h *Handler) handleStop(c *gin.Context) {
	id := c.Param("id")
	h.rp.ServeHTTP(safeWriter{c.Writer}, c.Request)
	if c.Writer.Status() >= 200 && c.Writer.Status() < 300 {
		ctx := context.WithoutCancel(c.Request.Context())
		go h.billing.OnStop(ctx, id)
		if h.broker != nil {
			go func() {
				if h.isAccountSandbox(ctx, id) {
					return
				}
				if berr := h.broker.deregisterSession(ctx, id); berr != nil {
					h.log.Warn("broker deregister (stop)", zap.String("id", id), zap.Error(berr))
				}
			}()
		}
	}
}

func (h *Handler) handleDelete(c *gin.Context) {
	id := c.Param("id")
	h.rp.ServeHTTP(safeWriter{c.Writer}, c.Request)
	if c.Writer.Status() >= 200 && c.Writer.Status() < 300 {
		ctx := context.WithoutCancel(c.Request.Context())
		go h.billing.OnDelete(ctx, id)
		if h.broker != nil {
			go func() {
				if h.isAccountSandbox(ctx, id) {
					return
				}
				if berr := h.broker.deregisterSession(ctx, id); berr != nil {
					h.log.Warn("broker deregister (delete)", zap.String("id", id), zap.Error(berr))
				}
			}()
		}
	}
}

func (h *Handler) handleArchive(c *gin.Context) {
	id := c.Param("id")
	h.rp.ServeHTTP(safeWriter{c.Writer}, c.Request)
	if c.Writer.Status() >= 200 && c.Writer.Status() < 300 {
		go h.billing.OnArchive(context.WithoutCancel(c.Request.Context()), id)
	}
}

// handleEnsureBilling ensures a billing session exists for a sandbox that was
// successfully created but whose billing hook may not have fired (e.g. because
// the HTTP connection dropped before the 2xx response was delivered).
// Idempotent: if a session already exists, this is a no-op.
func (h *Handler) handleEnsureBilling(c *gin.Context) {
	id := c.Param("id")
	wallet := c.GetString("wallet_address")
	if sb, err := h.dtona.GetSandbox(c.Request.Context(), id); err == nil && billingmode.IsAccount(sb.Labels) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
		return
	}
	go h.billing.EnsureSession(context.WithoutCancel(c.Request.Context()), id, wallet)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleSSHAccess creates a temporary SSH access token for a sandbox and
// returns the sshCommand with the gateway host rewritten if configured.
// Sealed sandboxes are rejected — SSH is an external access channel.
func (h *Handler) handleSSHAccess(c *gin.Context) {
	id := c.Param("id")

	// Check sealed status. withOwner already confirmed ownership, so we only
	// need the label here; the extra GetSandbox call is acceptable on this path.
	sb, err := h.dtona.GetSandbox(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "ssh access failed"})
		return
	}
	if sealBlocksAccess(sb) {
		c.JSON(http.StatusForbidden, gin.H{"error": "sealed sandbox: SSH access not allowed"})
		return
	}

	h.grantSSHAccess(c, id)
}

func (h *Handler) grantSSHAccess(c *gin.Context, id string) {
	access, err := h.dtona.CreateSSHAccess(c.Request.Context(), id)
	if err != nil {
		h.log.Warn("ssh-access failed", zap.String("id", id), zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": "ssh access failed"})
		return
	}
	// If SSH_GATEWAY_HOST is configured, rewrite the host in the SSH command
	// server-side. Otherwise leave localhost as a placeholder for the frontend
	// to replace with window.location.hostname.
	if h.sshGatewayHost != "" {
		access.SSHCommand = strings.ReplaceAll(access.SSHCommand, "localhost", h.sshGatewayHost)
	}
	c.JSON(http.StatusOK, access)
}

// handleArchiveAll stops then archives every started/starting sandbox.
// Admin-only. Daytona requires stop before archive: stop removes the
// container, archive then backs up the filesystem to object storage so it can
// be restored later.
func (h *Handler) handleArchiveAll(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}

	sandboxes, err := h.dtona.ListSandboxes(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream error"})
		return
	}

	var archived, skipped, failed []string
	for _, s := range sandboxes {
		state := strings.ToLower(s.State)
		switch state {
		case "started", "starting":
			// Must stop before archive (Daytona requires stopped state).
			// Ignore stop errors — sandbox may already be transitioning.
			if err := h.dtona.StopSandbox(c.Request.Context(), s.ID); err != nil {
				h.log.Warn("archive-all: stop error (continuing)", zap.String("id", s.ID), zap.Error(err))
			}
			if err := h.dtona.WaitStopped(c.Request.Context(), s.ID); err != nil {
				h.log.Warn("archive-all: wait stopped failed", zap.String("id", s.ID), zap.Error(err))
				failed = append(failed, s.ID)
				continue
			}
			fallthrough // now stopped — archive below
		case "stopped":
			// Already stopped: archive directly.
			if err := h.dtona.ArchiveSandbox(c.Request.Context(), s.ID); err != nil {
				h.log.Warn("archive-all: archive failed", zap.String("id", s.ID), zap.Error(err))
				failed = append(failed, s.ID)
			} else {
				archived = append(archived, s.ID)
				// Fire billing hook: generates final voucher + clears Redis session.
				go h.billing.OnArchive(context.WithoutCancel(c.Request.Context()), s.ID)
			}
		default:
			skipped = append(skipped, s.ID)
		}
	}
	c.JSON(http.StatusOK, gin.H{"archived": archived, "skipped": skipped, "failed": failed})
}

// handleForceDelete deletes any sandbox regardless of owner. Admin only.
func (h *Handler) handleForceDelete(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}
	id := c.Param("id")
	// Rewrite to DELETE /api/sandbox/:id and forward
	c.Request.Method = http.MethodDelete
	c.Request.URL.Path = "/api/sandbox/" + id
	h.rp.ServeHTTP(safeWriter{c.Writer}, c.Request)
	if c.Writer.Status() >= 200 && c.Writer.Status() < 300 {
		go h.billing.OnDelete(context.WithoutCancel(c.Request.Context()), id)
	}
}

// handleForceStop stops any sandbox regardless of owner. Admin only.
// Semantically distinct from owner-stop ("user finished work"): force-stop
// signals an operator-induced halt, which downstream pipelines (alerts,
// refunds, attestation revocation) may want to treat differently.
//
// Synchronous: blocks until Daytona reports the sandbox in stopped/archived/error
// state. Daytona's /stop API is async — returning eagerly to the caller leaves
// a window where a follow-up start can race the in-progress stop and push the
// sandbox into errored state. Callers can rely on a 2xx here meaning the
// sandbox is genuinely stopped.
func (h *Handler) handleForceStop(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}
	id := c.Param("id")
	h.log.Info("admin force-stop", zap.String("admin", wallet), zap.String("sandbox", id))

	if err := h.dtona.StopSandbox(c.Request.Context(), id); err != nil {
		h.log.Warn("admin force-stop: stop call failed", zap.String("id", id), zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	waitCtx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	if err := h.dtona.WaitStopped(waitCtx, id); err != nil {
		h.log.Warn("admin force-stop: wait stopped failed", zap.String("id", id), zap.Error(err))
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "stopped state timeout: " + err.Error()})
		return
	}

	ctx := context.WithoutCancel(c.Request.Context())
	h.billing.OnStop(ctx, id)
	if h.broker != nil && !h.isAccountSandbox(ctx, id) {
		if berr := h.broker.deregisterSession(ctx, id); berr != nil {
			h.log.Warn("broker deregister (force-stop)", zap.String("id", id), zap.Error(berr))
		}
	}
	c.JSON(http.StatusOK, gin.H{"id": id, "state": "stopped"})
}

// handleAuditLog returns the local Redis-backed billing event log
// (created / stopped / auto_stopped / settled). Distinct from /events,
// which queries on-chain VoucherSettled. Admin-only because the log spans
// all owners.
func (h *Handler) handleAuditLog(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}
	list, err := events.List(c.Request.Context(), h.rdb)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if list == nil {
		list = []events.Event{}
	}
	c.JSON(http.StatusOK, list)
}

const (
	eventsReach  = 31 * 24 * time.Hour
	eventsAtMost = 500
)

var eventsLimit = time.Minute

// handleEvents returns the settlements of this contract, newest first: those of
// the last seven days, or since ?since=<unix time>. Chain data is public, so
// anybody may ask; the chain is read for one caller at a time and for the last
// eventsReach only.
func (h *Handler) handleEvents(c *gin.Context) {
	if h.eventFetcher == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "events not configured"})
		return
	}
	now := time.Now()
	sinceTimestamp := uint64(now.Add(-7 * 24 * time.Hour).Unix())
	if s := c.Query("since"); s != "" {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid since"})
			return
		}
		if n != 0 {
			sinceTimestamp = max(n, uint64(now.Add(-eventsReach).Unix()))
		}
	}
	page := 0
	if s := c.Query("page"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page"})
			return
		}
		page = n
	}
	pageSize := 50
	if s := c.Query("page_size"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid page_size"})
			return
		}
		if pageSize = n; n == 0 || n > eventsAtMost {
			pageSize = eventsAtMost
		}
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), eventsLimit)
	defer cancel()
	done, err := h.eventsTurn.Lock(ctx, "")
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "the chain is being read for others; try again"})
		return
	}
	defer done()
	evts, total, currentBlock, err := h.eventFetcher.GetVoucherEvents(ctx, sinceTimestamp, page, pageSize)
	if err != nil {
		h.log.Error("GetVoucherEvents", zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": "chain query failed"})
		return
	}
	type row struct {
		User      string `json:"user"`
		Provider  string `json:"provider"`
		TotalFee  string `json:"total_fee"`
		Nonce     string `json:"nonce"`
		Status    string `json:"status"`
		TxHash    string `json:"tx_hash"`
		Block     uint64 `json:"block"`
		Timestamp uint64 `json:"timestamp"`
	}
	result := make([]row, len(evts))
	for i, e := range evts {
		result[i] = row{
			User:      e.User.Hex(),
			Provider:  e.Provider.Hex(),
			TotalFee:  e.TotalFee.String(),
			Nonce:     e.Nonce.String(),
			Status:    e.Status.String(),
			TxHash:    e.TxHash,
			Block:     e.Block,
			Timestamp: e.Timestamp,
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"current_block": currentBlock,
		"since":         sinceTimestamp,
		"total":         total,
		"page":          page,
		"page_size":     pageSize,
		"events":        result,
	})
}

// handleSessions lists all sandboxes enriched with billing session data
// (accrued fees) where available. Admin only.
func (h *Handler) handleSessions(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}

	// Fetch all sandboxes from Daytona
	sandboxes, err := h.dtona.ListSandboxes(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream error"})
		return
	}

	// Fetch active billing sessions indexed by sandbox ID
	sessions, err := billing.ScanAllSessions(c.Request.Context(), h.rdb)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	sessionMap := make(map[string]billing.Session, len(sessions))
	for _, s := range sessions {
		sessionMap[s.SandboxID] = s
	}

	type row struct {
		SandboxID     string `json:"sandbox_id"`
		Owner         string `json:"owner"`
		State         string `json:"state"`
		NextVoucherAt int64  `json:"next_voucher_at,omitempty"`
		PricePerSec   string `json:"price_per_sec,omitempty"`
	}
	result := make([]row, 0, len(sandboxes))
	for _, sb := range sandboxes {
		r := row{
			SandboxID: sb.ID,
			Owner:     sb.Labels[ownerLabel],
			State:     sb.State,
		}
		if sess, ok := sessionMap[sb.ID]; ok {
			r.NextVoucherAt = sess.NextVoucherAt
			r.PricePerSec = sess.PricePerSec
		}
		result = append(result, r)
	}
	c.JSON(http.StatusOK, result)
}

// handleCloseSession deletes the billing session for one sandbox and
// deregisters it from the broker. Used to clean up orphan sessions left
// behind when Daytona auto-archives a sandbox (bypassing OnStop). Admin only.
//
// Charging continues from the user's pre-deducted reserve until this is
// called, so the action is one-shot and idempotent: calling it on a sandbox
// without an open session is a no-op success.
func (h *Handler) handleCloseSession(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}
	id := c.Param("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "sandbox id required"})
		return
	}
	ctx := c.Request.Context()
	if err := billing.DeleteSession(ctx, h.rdb, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	h.BrokerDeregister(ctx, id)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── Labels ──────────────────────────────────────────────────────────────────

func (h *Handler) handleLabels(c *gin.Context) {
	// Daytona's replaceLabels is a wholesale replace, so the protected labels
	// must be re-injected from the live sandbox — a payload-only strip would
	// have the replace DELETE them (ownership bricked; sealed flag cleared →
	// SSH/toolbox reopen and the seal key becomes readable).
	sb, err := h.dtona.GetSandbox(c.Request.Context(), c.Param("id"))
	if err != nil || sb == nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "sandbox lookup failed"})
		return
	}
	body, _ := io.ReadAll(c.Request.Body)
	merged, err := MergeProtectedLabels(body, sb.Labels)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid label payload"})
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(merged))
	c.Request.ContentLength = int64(len(merged))
	h.forward(c)
}

// ── List ────────────────────────────────────────────────────────────────────

func (h *Handler) handleList(c *gin.Context) {
	if isAppRequest(c) {
		if h.Account == nil {
			c.JSON(http.StatusForbidden, gin.H{"error": "account route not configured"})
			return
		}
		h.accountList(c)
		return
	}
	if refuseOnBehalfOf(c) {
		return
	}
	wallet := c.GetString("wallet_address")
	sandboxes, err := h.dtona.ListSandboxes(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream error"})
		return
	}
	var filtered []daytona.Sandbox
	for _, s := range sandboxes {
		if billingmode.IsAccount(s.Labels) {
			continue
		}
		if strings.EqualFold(s.Labels[ownerLabel], wallet) {
			filtered = append(filtered, s)
		}
	}
	c.JSON(http.StatusOK, filtered)
}

// handleVolumesList gates GET /api/volumes to admins. Volumes are not a wired
// feature in 0g-sandbox (no create path, so they carry no daytona-owner label),
// which means an owner-scoped filter has nothing to match on and forwarding as
// admin to a non-admin caller would leak every tenant's volume IDs. Deny-by-
// default: admins get the raw list (ops view), everyone else gets 403. When the
// volume feature is built, replace this with an owner-scoped list (filter the
// forwarded response by the caller's daytona-owner label).
func (h *Handler) handleVolumesList(c *gin.Context) {
	if !h.isAdmin(c.GetString("wallet_address")) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}
	h.forward(c)
}

// handleListSnapshots lists all Daytona snapshots. Snapshots are admin-managed
// base images; any authenticated user may see and use them.
func (h *Handler) handleListSnapshots(c *gin.Context) {
	h.forward(c)
}

// handleSnapshotCreate registers a Docker image as a named Daytona snapshot.
// Admin-only: accepts {name, imageName}, forwards to Daytona internally.
//
// Before forwarding, the caller-supplied imageName is resolved to its content
// digest and rewritten to a derived tag "<repo>:d-<shortdigest>" (created in
// the registry alongside the original tag). This freezes the snapshot to one
// specific image revision: if the caller later re-pushes the same base tag
// with different content, they must delete and recreate the snapshot to pick
// it up. That delete+create cycle produces a new derived tag, which in turn
// generates a fresh Daytona-side cache key on the runner — otherwise stale
// wrapped images keyed on the old imageName get reused and the new sandbox
// silently runs old content.
//
// We use a derived tag rather than "<repo>@sha256:..." because Daytona
// rejects digest-form imageNames as "invalid reference format".
func (h *Handler) handleSnapshotCreate(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "read body"})
		return
	}

	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return
	}
	imageName, _ := m["imageName"].(string)
	if imageName == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "imageName required"})
		return
	}
	// Daytona matches a UUID-shaped create reference against snapshot ids as
	// well as names, so such a name could stand for another snapshot.
	if name, _ := m["name"].(string); uuidShaped.MatchString(name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "snapshot names must not be UUID-shaped"})
		return
	}

	pinned, err := registry.TagByDigest(c.Request.Context(), imageName)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":  "resolve image digest failed",
			"detail": err.Error(),
		})
		return
	}
	m["imageName"] = pinned

	newBody, err := json.Marshal(m)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "marshal body"})
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(newBody))
	c.Request.ContentLength = int64(len(newBody))

	h.forward(c)
}

// handleSnapshotDelete deletes a snapshot by ID. Admin-only.
//
// Daytona has a bug where DELETE succeeds but then the audit log INSERT fails
// because the admin key carries no actorId in the request context, causing a
// spurious 500. We detect this case: if Daytona returns 500, we verify the
// snapshot is actually gone and return 200 if so.
//
// On successful delete, the derived "<repo>:d-<shortdigest>" tag that
// handleSnapshotCreate planted in the registry is removed too — otherwise
// those tags accumulate indefinitely. Caller-supplied tags and tags still
// referenced by other snapshots are left alone.
func (h *Handler) handleSnapshotDelete(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if !h.isAdmin(wallet) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}

	snapshotID := c.Param("id")

	// Capture imageName before the delete; afterwards the snapshot is gone
	// and we'd have nothing to clean up against.
	var imageName string
	if pre, err := h.dtona.GetSnapshot(c.Request.Context(), snapshotID); err == nil && pre != nil {
		imageName = pre.ImageName
	}

	rec := httptest.NewRecorder()
	h.rp.ServeHTTP(rec, c.Request)

	deleted := rec.Code >= 200 && rec.Code < 300
	if !deleted && rec.Code == http.StatusInternalServerError {
		// Daytona audit-log bug — verify whether the delete actually went through.
		if snap, err := h.dtona.GetSnapshot(c.Request.Context(), snapshotID); err == nil && snap == nil {
			deleted = true
		}
	}

	if !deleted {
		copyRecorder(c, rec)
		return
	}

	h.cleanupDerivedTag(c.Request.Context(), snapshotID, imageName)
	c.Status(http.StatusOK)
}

// cleanupDerivedTag removes the derived "<repo>:d-<shortdigest>" tag from the
// internal registry, but only if no other snapshot still references it. Tag
// deletion failure is non-fatal — we've already deleted the Daytona snapshot.
func (h *Handler) cleanupDerivedTag(ctx context.Context, snapshotID, imageName string) {
	if imageName == "" || !registry.IsDerivedTag(imageName) {
		return
	}

	snaps, err := h.dtona.ListSnapshots(ctx)
	if err != nil {
		h.log.Warn("snapshot delete: list snapshots for tag cleanup",
			zap.String("id", snapshotID), zap.Error(err))
		return
	}
	for _, s := range snaps {
		if s.ID != snapshotID && s.ImageName == imageName {
			// Another snapshot still uses this content-addressed tag.
			return
		}
	}

	if err := registry.DeleteTag(ctx, imageName); err != nil {
		h.log.Warn("snapshot delete: registry tag cleanup failed",
			zap.String("id", snapshotID), zap.String("tag", imageName), zap.Error(err))
	}
}

func copyRecorder(c *gin.Context, rec *httptest.ResponseRecorder) {
	for k, vs := range rec.Header() {
		for _, v := range vs {
			c.Header(k, v)
		}
	}
	c.Data(rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes())
}

// ── Helpers ──────────────────────────────────────────────────────────────────

// handleUsage answers GET /api/sandbox/:id/usage: the sandbox's own CPU,
// memory, task, network and disk numbers, its requested disk size, and why
// it was last stopped for disk, if it was (#148).
func (h *Handler) handleUsage(c *gin.Context) {
	if h.Usage == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage monitoring is not enabled on this provider"})
		return
	}
	sb, err := h.dtona.GetSandbox(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "sandbox lookup failed"})
		return
	}
	c.JSON(http.StatusOK, h.Usage.Report(c.Request.Context(), sb.ID, sb.Disk))
}

// sandboxAction is a /sandbox/:id/<action> the proxy handles itself instead of
// forwarding: the method it answers and its handler, access check included.
type sandboxAction struct {
	method  string
	handler func(h *Handler) gin.HandlerFunc
}

// sandboxActions are the actions handleCatchAll dispatches by name: lifecycle
// operations with billing hooks, admin overrides, and label protection. The
// same table decides which spellings are refused as aliases (isManagedAlias),
// so an action added here is covered by both.
var sandboxActions = map[string]sandboxAction{
	"/start":          {http.MethodPost, func(h *Handler) gin.HandlerFunc { return h.withGrant("start", h.withOwner(h.handleStart)) }},
	"/stop":           {http.MethodPost, func(h *Handler) gin.HandlerFunc { return h.withGrant("stop", h.withOwnerOrAdmin(h.handleStop)) }},
	"/archive":        {http.MethodPost, func(h *Handler) gin.HandlerFunc { return h.withOwnerOrAdmin(h.handleArchive) }},
	"/ensure-billing": {http.MethodPost, func(h *Handler) gin.HandlerFunc { return h.withOwnerOrAdmin(h.handleEnsureBilling) }},
	"/ssh-access":     {http.MethodPost, func(h *Handler) gin.HandlerFunc { return h.withOwner(h.handleSSHAccess) }},
	"/force":          {http.MethodDelete, func(h *Handler) gin.HandlerFunc { return h.handleForceDelete }},
	"/force-stop":     {http.MethodPost, func(h *Handler) gin.HandlerFunc { return h.handleForceStop }},
	"/labels":         {http.MethodPut, func(h *Handler) gin.HandlerFunc { return h.withOwner(h.handleLabels) }},
	// Numbers only, no workload content: open to admins, and to the owner of
	// a sealed sandbox.
	"/usage": {http.MethodGet, func(h *Handler) gin.HandlerFunc { return h.withOwnerOrAdmin(h.handleUsage) }},
}

// blockedActions are sandbox settings the proxy owns (InjectOwner fixes them at
// create). Daytona takes the value as a further path segment
// (/autostop/:interval, /autoarchive/:interval), so they match on the first
// segment of the action.
var blockedActions = map[string]bool{"/autostop": true, "/autoarchive": true}

func AppRouteGate() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader(appauth.AppIDHeader) == "" {
			c.Next()
			return
		}
		pattern := c.FullPath()
		if i := strings.Index(pattern, "/sandbox"); i > 0 {
			pattern = pattern[i:]
		}
		allowed := false
		switch pattern {
		case "/sandbox":
			allowed = c.Request.Method == http.MethodPost || c.Request.Method == http.MethodGet
		case "/sandbox/:id":
			allowed = c.Request.Method == http.MethodGet || c.Request.Method == http.MethodDelete
		case "/sandbox/:id/*action":
			allowed = c.Request.Method == http.MethodPost
			if allowed {
				switch c.Param("action") {
				case "/start", "/stop", "/archive", "/ssh-access":
				default:
					allowed = false
				}
			}
			if !allowed && c.Param("action") == "/ssh-access" {
				c.AbortWithStatusJSON(http.StatusMethodNotAllowed, gin.H{"error": "ssh-access requires POST"})
				return
			}
		case "/toolbox/:id/*action", "/api/toolbox/:id/*action":
			allowed = true
		}
		if !allowed {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "the account route does not serve this path"})
			return
		}
		c.Next()
	}
}

// isManagedAlias reports whether action is a non-canonical spelling of the
// sandbox itself or of an action the proxy handles or blocks by name.
//
// Daytona's router keeps Express's defaults: it ignores case and a trailing
// slash, so "/Start", "/start/" and "/START/" are all its start operation.
// Any such alias would fall through to the transparent proxy and reach Daytona
// as admin without the billing hook, label protection or admin check its
// canonical spelling gets here. A bare "/" (the sandbox itself) would let a
// DELETE skip handleDelete's billing cleanup.
func isManagedAlias(action string) bool {
	norm := strings.ToLower(strings.TrimRight(action, "/"))
	if norm == action {
		return false
	}
	_, handled := sandboxActions[norm]
	return norm == "" || handled || blockedActions[norm]
}

// passthroughActions are the Daytona sandbox actions an owner reaches through
// the catch-all, by method and path segments; ":port" stands for a port
// number. The forward runs as Daytona's admin, so the catch-all is only as
// safe as the least-guarded action it reaches. Listing what owners use keeps
// out every other Daytona action, including any Daytona adds later; one is
// added here only once billing and the proxy's policies account for it.
var passthroughActions = []struct {
	method string
	path   []string
}{
	// A port's preview URL and the owner's preview token (CLAUDE.md,
	// publicPorts). The token is the sandbox's own: it opens every port, the
	// system ports included, and does not expire.
	{http.MethodGet, []string{"ports", ":port", "preview-url"}},
	// Revoke SSH access; granting it is /ssh-access in sandboxActions.
	{http.MethodDelete, []string{"ssh-access"}},
}

// isPassthroughAction reports whether method and action name an entry of
// passthroughActions, in its exact spelling.
func isPassthroughAction(method, action string) bool {
	segs := strings.Split(strings.TrimPrefix(action, "/"), "/")
	for _, a := range passthroughActions {
		if a.method == method && segmentsMatch(a.path, segs) {
			return true
		}
	}
	return false
}

func segmentsMatch(pattern, segs []string) bool {
	if len(pattern) != len(segs) {
		return false
	}
	for i, p := range pattern {
		if p == ":port" {
			n, err := strconv.Atoi(segs[i])
			if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != segs[i] {
				return false
			}
		} else if segs[i] != p {
			return false
		}
	}
	return true
}

// firstSegment returns the leading "/segment" of p: "/autostop/30" → "/autostop".
func firstSegment(p string) string {
	if i := strings.IndexByte(strings.TrimPrefix(p, "/"), '/'); i >= 0 {
		return p[:i+1]
	}
	return p
}

// handleCatchAll dispatches all /sandbox/:id/<action> requests.
// Gin requires a single catch-all to avoid routing-tree conflicts between
// static sub-paths and wildcard segments.
func (h *Handler) handleCatchAll(c *gin.Context) {
	if h.dispatchAccountAction(c) {
		return
	}
	action := c.Param("action") // e.g. "/start", "/stop", "/autostop/30", "/labels"

	// Only the canonical spelling of a managed action is accepted. Other paths
	// keep their spelling: toolbox and passthrough paths can mean something
	// different with a trailing slash.
	if isManagedAlias(action) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "non-canonical sandbox action path"})
		return
	}

	// ── Blocked actions ────────────────────────────────────────────────────
	if blockedActions[firstSegment(strings.ToLower(action))] {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "managed by billing proxy"})
		return
	}

	// ── Lifecycle with billing hooks, admin overrides, label protection ────
	if a, ok := sandboxActions[action]; ok && a.method == c.Request.Method {
		a.handler(h)(c)
		return
	}

	// ── Transparent proxy: listed actions only (owner check, sealed denied) ─
	// Refused before any lookup, so the answer says nothing about the sandbox.
	// The action is matched decoded but forwarded as sent, so a path in any
	// encoding but the plain one (RawPath set) is another spelling, refused.
	if c.Request.URL.RawPath != "" || !isPassthroughAction(c.Request.Method, action) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "sandbox action not available through this provider"})
		return
	}
	// Even the listed actions are denied on a sealed sandbox: a port preview
	// URL or token is a path to any port, not just the attested :8080, and
	// sealing promises the owner no channel into the workload beyond it. The
	// lifecycle operations a sealed owner legitimately needs all have their
	// own entries in sandboxActions and are unaffected.
	h.withOwnerNotSealed(h.stripVolumesThenForward)(c)
}

// stripVolumesThenForward removes any caller-supplied "volumes" (any case) from
// a JSON body before the transparent forward. The catch-all forwards
// sandbox-scoped actions to Daytona as admin; if one listed in
// passthroughActions ever accepts volume attach/modify, an unvalidated volumes
// array would reopen the cross-tenant mount closed at create (deny-by-default
// until per-volume ownership validation lands, #81). Non-JSON or empty bodies
// pass through untouched.
func (h *Handler) stripVolumesThenForward(c *gin.Context) {
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		body, err := io.ReadAll(c.Request.Body)
		if err == nil {
			var m map[string]any
			if json.Unmarshal(body, &m) == nil {
				changed := false
				for k := range m {
					if strings.EqualFold(k, "volumes") {
						delete(m, k)
						changed = true
					}
				}
				if changed {
					if nb, err := json.Marshal(m); err == nil {
						body = nb
					}
				}
			}
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
			c.Request.ContentLength = int64(len(body))
		}
	}
	h.forward(c)
}

// withOwner wraps a handler with an ownership check.
func (h *Handler) withAppFallback(wallet gin.HandlerFunc, account gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if isAppRequest(c) {
			if h.Account == nil {
				c.JSON(http.StatusForbidden, gin.H{"error": "account route not configured"})
				return
			}
			account(c)
			return
		}
		wallet(c)
	}
}

func (h *Handler) withOwner(next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		wallet := c.GetString("wallet_address")
		if err := CheckOwner(c.Request.Context(), h.dtona, id, wallet); err != nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		next(c)
	}
}

// withOwnerOrAdmin lets admins act on any sandbox without holding the owner
// key, while still enforcing ownership for non-admins. The /sandbox/:id/force*
// routes predate this and remain as explicit operator-intent endpoints (the
// distinct path makes operator overrides easy to audit), but the standard
// /stop and /delete routes route through here so admins don't need the side
// path for routine cleanup.
func (h *Handler) withOwnerOrAdmin(next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		if h.isAdmin(wallet) {
			next(c)
			return
		}
		id := c.Param("id")
		if err := CheckOwner(c.Request.Context(), h.dtona, id, wallet); err != nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		next(c)
	}
}

// withOwnerNotSealed wraps a handler with ownership + sealed checks.
// Used for toolbox routes and the transparent sandbox catch-all: sealed
// sandboxes block every remote access channel into the workload.
func (h *Handler) withOwnerNotSealed(next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		wallet := c.GetString("wallet_address")
		sb, err := h.dtona.GetSandbox(c.Request.Context(), id)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		owner := sb.Labels[ownerLabel]
		if billingmode.IsAccount(sb.Labels) || !strings.EqualFold(owner, wallet) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		if sealBlocksAccess(sb) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "sealed sandbox: external access not allowed"})
			return
		}
		next(c)
	}
}

// forward passes the request to Daytona as-is.
func (h *Handler) forward(c *gin.Context) {
	h.rp.ServeHTTP(safeWriter{c.Writer}, c.Request)
}

// safeWriter wraps gin.ResponseWriter and overrides CloseNotify so that the
// reverse proxy never triggers a type-assertion on the underlying writer.
// gin.ResponseWriter implements the deprecated http.CloseNotifier, but the
// concrete writer in tests (*httptest.ResponseRecorder) does not, causing a
// panic inside net/http when the interface method is called.
//
//nolint:staticcheck
type safeWriter struct{ gin.ResponseWriter }

//nolint:staticcheck
func (s safeWriter) CloseNotify() <-chan bool { return make(chan bool, 1) }

// intervalCost returns the compute cost for one voucher interval given cpu/mem.
// Uses per-resource prices if set; falls back to flat computePricePerSec.
func (h *Handler) intervalCost(cpu, memGB int) *big.Int {
	interval := big.NewInt(h.voucherIntervalSec)
	if h.pricePerCPUPerSec != nil && h.pricePerCPUPerSec.Sign() > 0 ||
		h.pricePerMemGBPerSec != nil && h.pricePerMemGBPerSec.Sign() > 0 {
		cpuCost := new(big.Int).Mul(h.pricePerCPUPerSec, big.NewInt(int64(cpu)))
		memCost := new(big.Int).Mul(h.pricePerMemGBPerSec, big.NewInt(int64(memGB)))
		perSec := new(big.Int).Add(cpuCost, memCost)
		return new(big.Int).Mul(perSec, interval)
	}
	return new(big.Int).Mul(h.computePricePerSec, interval)
}

// extractID tries to parse {"id": "..."} from a JSON response body.
func extractID(body []byte) string {
	var m struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&m); err == nil {
		return m.ID
	}
	return ""
}

// extractResources parses cpu and memory from a Daytona sandbox JSON response.
// Returns (0, 0) if parsing fails; callers fall back to flat-rate billing.
func extractResources(body []byte) (cpu, memGB int) {
	var m struct {
		CPU    int `json:"cpu"`
		Memory int `json:"memory"`
	}
	json.NewDecoder(bytes.NewReader(body)).Decode(&m) //nolint:errcheck
	return m.CPU, m.Memory
}

// availableBalance returns chainBalance - reserved, floored at zero.
// availableBalance is the balance a caller may spend on new work: the on-chain
// balance minus in-flight reservations minus any outstanding held debt.
// Outstanding debt is settled (oldest first) before new compute, so it is not
// available — a user with debt must top up enough to cover it before starting
// or creating a sandbox. Clamped at zero.
func availableBalance(chainBalance, reserved, heldDebt *big.Int) *big.Int {
	available := new(big.Int).Sub(chainBalance, reserved)
	if heldDebt != nil {
		available.Sub(available, heldDebt)
	}
	if available.Sign() < 0 {
		available.SetInt64(0)
	}
	return available
}

// handleBalance returns the caller's balance exactly as the create/start gates
// compute it, so a user can see WHY a launch is rejected instead of only
// hitting the 402: on-chain balance, in-flight reservations, outstanding held
// debt (must be topped up and settled before new work), and the resulting
// spendable remainder.
func (h *Handler) handleBalance(c *gin.Context) {
	wallet := c.GetString("wallet_address")
	if h.balCheck == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "balance check not configured"})
		return
	}
	balance, err := h.balCheck.GetBalance(c.Request.Context(), common.HexToAddress(wallet), common.HexToAddress(h.providerAddress))
	if err != nil {
		h.log.Error("balance lookup", zap.String("wallet", wallet), zap.Error(err))
		c.JSON(http.StatusBadGateway, gin.H{"error": "balance lookup failed"})
		return
	}
	reserved := billing.GetReserved(c.Request.Context(), h.rdb, wallet, h.providerAddress)
	held, pending := h.outstandingDebt(c.Request.Context(), wallet)
	debt := new(big.Int).Add(held, pending)
	c.JSON(http.StatusOK, gin.H{
		"provider": h.providerAddress,
		"balance":  balance.String(),
		"reserved": reserved.String(),
		// held debt (parked, needs top-up) + pending settlement (queued, will be
		// charged as soon as the settler submits) — both already owed.
		"outstanding_debt":   held.String(),
		"pending_settlement": pending.String(),
		"available":          availableBalance(balance, reserved, debt).String(),
	})
}

// outstandingDebt returns what the user already owes this provider but has not
// yet been charged on-chain, in two parts:
//
//   - held: parked unpayable debt (voucher:held:<user>:<provider>);
//   - pending: vouchers still sitting in the settle queue — accrued usage that
//     WILL be deducted as soon as the settler submits it. While the settler is
//     stalled this can be large (and the raw chain balance correspondingly
//     misleading), so the gates and the balance endpoint must count it.
//
// Lookup failures degrade to zero (logged) — a transient Redis error must not
// wrongly block a create/start. Note this is deliberately fail-open: during a
// Redis hiccup a debt-carrying user could pass the gate. Accepted because it
// matches the existing GetReserved posture, a down Redis breaks session
// creation anyway, and the on-chain settle path remains the money authority.
func (h *Handler) outstandingDebt(ctx context.Context, wallet string) (held, pending *big.Int) {
	user := common.HexToAddress(wallet)
	provider := common.HexToAddress(h.providerAddress)
	held, err := voucher.HeldDebt(ctx, h.rdb, user, provider)
	if err != nil {
		h.log.Warn("held debt lookup failed; treating as zero", zap.String("wallet", wallet), zap.Error(err))
		held = new(big.Int)
	}
	queueKey := fmt.Sprintf(voucher.VoucherQueueKeyFmt, provider.Hex())
	pending, err = voucher.QueuedPending(ctx, h.rdb, queueKey, user, provider)
	if err != nil {
		h.log.Warn("queued pending lookup failed; treating as zero", zap.String("wallet", wallet), zap.Error(err))
		pending = new(big.Int)
	}
	return held, pending
}

// createField returns the string value of a top-level create field, read by
// its exact name as Daytona reads it. A struct decode would also match folded
// spellings ("Snapshot", "ſnapshot") that Daytona ignores.
func createField(body []byte, key string) string {
	var m map[string]json.RawMessage
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&m); err != nil {
		return ""
	}
	var v string
	json.Unmarshal(m[key], &v) //nolint:errcheck
	return v
}

// extractSnapshotName parses the "snapshot" field from a sandbox create request body.
func extractSnapshotName(body []byte) string {
	return createField(body, "snapshot")
}

// extractSealed parses the "sealed" boolean from a sandbox create request body.
func extractSealed(body []byte) bool {
	var m struct {
		Sealed bool `json:"sealed"`
	}
	json.NewDecoder(bytes.NewReader(body)).Decode(&m) //nolint:errcheck
	return m.Sealed
}

// hasDirectImage reports whether the create body names an image directly
// (as opposed to a snapshot) — only direct refs are caller-controlled and
// need digest pinning.
func hasDirectImage(body []byte) bool {
	return createField(body, "image") != ""
}

// rewriteImage replaces the body's image field with the pinned reference.
func rewriteImage(body []byte, pinned string) ([]byte, error) {
	return setCreateField(body, "image", pinned)
}

// setCreateField sets one top-level field of a create body.
func setCreateField(body []byte, key, value string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	m[key] = value
	return json.Marshal(m)
}

// errSnapshotOverridesImage refuses a sealed create from a snapshot that does
// not run its image's own entrypoint: the certificate attests only the image.
var errSnapshotOverridesImage = errors.New("sealed containers must run their image's own entrypoint; this snapshot overrides it or is built from a Dockerfile")

// errSnapshotRunsOtherImage refuses a sealed create from a snapshot whose
// runner image (the copy Daytona made when the snapshot was created, which is
// what the runner starts) is not the image the certificate would name.
var errSnapshotRunsOtherImage = errors.New("sealed containers must run the image their certificate names; this snapshot's runner image differs from its image")

// sealedSource is what a sealed create starts.
type sealedSource struct {
	// image is the reference the certificate's image_hash is read from.
	image string
	// The rest describe a snapshot create and are empty for a direct image.
	// runRef is the snapshot record's ref: Daytona never runs imageName but
	// this copy of it, pushed to the internal registry at snapshot creation.
	// entrypoint is the record's entrypoint and snapshotID its id, which the
	// caller forwards so Daytona starts the record whose image was certified.
	runRef     string
	entrypoint []string
	snapshotID string
}

// resolveImageRef returns what a sealed create starts.
func (h *Handler) resolveImageRef(ctx context.Context, body []byte) (sealedSource, error) {
	if img := createField(body, "image"); img != "" {
		return sealedSource{image: img}, nil
	}
	ref := createField(body, "snapshot")
	if ref == "" {
		return sealedSource{}, fmt.Errorf("no image or snapshot specified")
	}
	snaps, err := h.dtona.ListSnapshots(ctx)
	if err != nil {
		return sealedSource{}, fmt.Errorf("list snapshots: %w", err)
	}
	s, err := resolveSnapshot(snaps, ref)
	if err != nil {
		return sealedSource{}, err
	}
	if s.BuildInfo != nil {
		return sealedSource{}, errSnapshotOverridesImage
	}
	return sealedSource{image: s.ImageName, runRef: s.Ref, entrypoint: s.Entrypoint, snapshotID: s.ID}, nil
}

// checkSnapshotRunsImage refuses (400) a snapshot whose runner would start
// anything other than the certified manifest of its image: a runner image
// with another image config, or a recorded entrypoint other than the image's
// own. Other statuses mean an image could not be read. Image configs are
// compared because the runner's pull and re-push can change the manifest
// digest but not the config, which names every layer by content.
func checkSnapshotRunsImage(ctx context.Context, src sealedSource, imageHash string) (int, error) {
	if src.runRef == "" {
		return http.StatusBadRequest, fmt.Errorf("snapshot %s has no runner image yet; wait until it is active", src.snapshotID)
	}
	pinned, err := registry.PinRef(src.image, imageHash)
	if err != nil {
		return http.StatusUnprocessableEntity, err
	}
	certified, err := registry.GetConfig(ctx, pinned)
	if err != nil {
		return http.StatusUnprocessableEntity, err
	}
	runs, err := registry.GetConfig(ctx, src.runRef)
	if err != nil {
		return http.StatusUnprocessableEntity, err
	}
	if runs.Digest != certified.Digest {
		return http.StatusBadRequest, errSnapshotRunsOtherImage
	}
	if len(src.entrypoint) > 0 && !slices.Equal(certified.Entrypoint, src.entrypoint) {
		return http.StatusBadRequest, errSnapshotOverridesImage
	}
	return 0, nil
}

// resolveSnapshot finds the one snapshot record a create reference names.
// Daytona matches the reference against record names and, when it is
// UUID-shaped, against record ids, then takes the first active match. A
// reference that matches more than one record is refused, as is a record whose
// id is also another record's name: the proxy forwards the id, and Daytona must
// not be able to resolve it to a different record.
func resolveSnapshot(snaps []daytona.Snapshot, ref string) (*daytona.Snapshot, error) {
	var match *daytona.Snapshot
	for i := range snaps {
		s := &snaps[i]
		if s.Name != ref && s.ID != ref {
			continue
		}
		if s.ID == "" {
			return nil, fmt.Errorf("snapshot %q has no id", ref)
		}
		if match != nil && match.ID != s.ID {
			return nil, fmt.Errorf("snapshot %q matches more than one snapshot record", ref)
		}
		match = s
	}
	if match == nil {
		return nil, fmt.Errorf("snapshot %q not found", ref)
	}
	for _, s := range snaps {
		if s.ID != match.ID && s.Name == match.ID {
			return nil, fmt.Errorf("snapshot %q matches more than one snapshot record", ref)
		}
	}
	return match, nil
}

// uuidShaped matches what Daytona treats as a snapshot id
// (apps/api/src/common/utils/uuid.ts).
var uuidShaped = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
