package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/billingmode"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/registry"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/0gfoundation/0g-sandbox/internal/turns"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const (
	acctOrderKeyPrefix = "acctorder:"
	inFlightOrderTTL   = 10 * time.Minute
	closedOrderTTL     = 30 * 24 * time.Hour
)

type AccountRate struct {
	CPUKSecMicros    int64 `json:"cpu_ksec_micros"`
	MemGBKSecMicros  int64 `json:"mem_gb_ksec_micros"`
	DiskGBKMinMicros int64 `json:"disk_gb_kmin_micros"`
}

type AccountRoute struct {
	Ledger       *acctusage.Ledger
	Rate         AccountRate
	MaxStaleSecs int64
	Retire       func(ctx context.Context, req acctusage.RetireRequest) (*acctusage.RetireResult, error)
	Orders       func(ctx context.Context) ([]acctusage.OrderView, bool, error)
	// Turns is taken by the broker's requests to start, stop, archive or delete
	// a sandbox and by the stops that settler.QueueAccountStop queues. An
	// operator's own requests, the stop for a full disk and the archive at
	// shutdown take none.
	Turns  turns.Turns
	Starts acctusage.Starts
}

func (h *Handler) accountStale(ctx context.Context) bool {
	if h.Account == nil {
		return false
	}
	state, err := h.Account.Ledger.StaleState(ctx, h.Account.MaxStaleSecs, time.Now().Unix())
	if err != nil {
		h.log.Error("acctusage: staleness could not be read from the store; refusing creates and starts", zap.Error(err))
		return true
	}
	return state == acctusage.StalePast
}

func (r AccountRate) String() string {
	return fmt.Sprintf("%d:%d:%d", r.CPUKSecMicros, r.MemGBKSecMicros, r.DiskGBKMinMicros)
}

type accountPayload struct {
	AccountID string       `json:"account_id"`
	Principal string       `json:"principal_id"`
	KeyID     string       `json:"key_id"`
	OrderID   string       `json:"order_id"`
	Rate      *AccountRate `json:"rate"`
}

const maxRetireBodyBytes = 4 << 10

func (h *Handler) accountOrdersList(c *gin.Context) {
	if h.Account == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "account route not configured"})
		return
	}
	if !h.isAdmin(c.GetString("wallet_address")) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}
	if h.Account.Orders == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "account route's sampler is not running"})
		return
	}
	orders, truncated, err := h.Account.Orders(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "order store unavailable"})
		return
	}
	if orders == nil {
		orders = []acctusage.OrderView{}
	}
	c.JSON(http.StatusOK, gin.H{"orders": orders, "truncated": truncated})
}

func (h *Handler) accountOrderRetire(c *gin.Context) {
	if h.Account == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "account route not configured"})
		return
	}
	if !h.isAdmin(c.GetString("wallet_address")) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
		return
	}
	if h.Account.Retire == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "account route's sampler is not running"})
		return
	}
	req, _, ok := signedRequestOf(c)
	if !ok {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing signed request"})
		return
	}
	orderID := c.Param("order_id")
	if req.BodySHA256 == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "retire requires a request-bound signature (action METHOD:path and body_sha256)"})
		return
	}
	if req.ResourceID != orderID {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "signed message bound to a different resource"})
		return
	}
	if req.Provider == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "signed message must include the provider address"})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxRetireBodyBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "read request body"})
		return
	}
	if len(raw) > maxRetireBodyBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large"})
		return
	}
	var body struct {
		Reason string `json:"reason"`
		Force  bool   `json:"force"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Reason == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "a non-empty reason is required"})
		return
	}
	res, err := h.Account.Retire(c.Request.Context(), acctusage.RetireRequest{
		OrderID: orderID, Reason: body.Reason, Wallet: c.GetString("wallet_address"), Force: body.Force,
	})
	if err != nil {
		var exists *acctusage.SandboxExistsError
		switch {
		case errors.Is(err, acctusage.ErrOrderNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "order not found"})
		case errors.Is(err, acctusage.ErrOrderClosed):
			c.JSON(http.StatusConflict, gin.H{"error": "order_closed"})
		case errors.As(err, &exists):
			c.JSON(http.StatusConflict, gin.H{"error": "sandbox_exists", "state": exists.State})
		case errors.Is(err, acctusage.ErrLookupUnavailable):
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: sandbox lookup failed"})
		case errors.Is(err, acctusage.ErrLockBusy):
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: sampler busy"})
		case errors.Is(err, acctusage.ErrRetireNotRecorded):
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: the store did not confirm the retire; it may still be carried out within 15 seconds, so look at GET /api/account/orders before anything else, then repeat it"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "the retire is recorded but not finished yet; it is finished on its own, or repeat it"})
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"order_id": orderID, "sandbox_id": res.Record.SandboxID, "state": "retired", "stop_queued": res.StopQueued})
}

func isAppRequest(c *gin.Context) bool {
	return c.GetString("app_id") != ""
}

func appPayload(c *gin.Context) (accountPayload, error) {
	var p accountPayload
	raw, ok := c.Get("app_payload")
	if !ok {
		return p, errors.New("missing app payload")
	}
	err := json.Unmarshal(raw.(json.RawMessage), &p)
	return p, err
}

func (h *Handler) answerAccountRateConflict(c *gin.Context, stored AccountRate) {
	c.JSON(http.StatusConflict, gin.H{"error": "rate_mismatch", "rate": stored})
}

func (h *Handler) accountCreate(c *gin.Context) {
	p, err := appPayload(c)
	if err != nil || p.AccountID == "" || p.OrderID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid app payload"})
		return
	}
	if h.accountStale(c.Request.Context()) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: broker unreachable"})
		return
	}
	orderKey := acctOrderKeyPrefix + p.OrderID
	led := orderLedger{
		OrderID: p.OrderID, AccountID: p.AccountID, Principal: p.Principal,
		KeyID: p.KeyID, Rate: h.Account.Rate.String(), CreatedAt: time.Now().Unix(), State: orderStateInFlight,
	}
	ledBytes, _ := json.Marshal(led)
	taken, err := h.rdb.SetNX(c.Request.Context(), orderKey, string(ledBytes), inFlightOrderTTL).Result()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "order store unavailable"})
		return
	}
	if !taken {
		existing, _ := h.rdb.Get(c.Request.Context(), orderKey).Result()
		var led orderLedger
		if json.Unmarshal([]byte(existing), &led) != nil && existing != "" {
			led.State = existing
		}
		switch led.State {
		case orderStateInFlight:
			c.JSON(http.StatusConflict, gin.H{"error": "order_in_progress"})
			return
		case orderStateClosed:
			c.JSON(http.StatusConflict, gin.H{"error": "order_closed"})
			return
		case "":
			c.JSON(http.StatusConflict, gin.H{"error": "order_in_progress"})
			return
		default:
			h.returnExistingAccountSandbox(c, led, p)
			return
		}
	}

	freeOrder := func() {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 2*time.Second)
		defer cancel()
		h.rdb.Del(delCtx, orderKey) //nolint:errcheck
	}

	if p.Rate == nil || *p.Rate != h.Account.Rate {
		freeOrder()
		h.answerAccountRateConflict(c, h.Account.Rate)
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		freeOrder()
		c.JSON(http.StatusBadRequest, gin.H{"error": "read body"})
		return
	}
	if err := requireSnapshotCreate(body); err != nil {
		freeOrder()
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	sealed := extractSealed(body)
	if err := ValidatePublicPorts(body, sealed); err != nil {
		freeOrder()
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !sealed && h.SealedOnly {
		freeOrder()
		c.JSON(http.StatusBadRequest, gin.H{"error": "this provider only accepts sealed sandboxes; set \"sealed\": true in the create request"})
		return
	}
	if sealed && h.sealKey == nil {
		freeOrder()
		c.JSON(http.StatusNotImplemented, gin.H{"error": "sealed containers not available: KMS app signer not configured"})
		return
	}
	if sealed && h.SealIssuer == nil {
		freeOrder()
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sealed issuer authentication not configured"})
		return
	}
	if h.Usage != nil {
		if err := h.Usage.AdmitCreate(); err != nil {
			freeOrder()
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "this provider's disk is nearly full and it is not taking new sandboxes; try again later or use another provider"})
			return
		}
	}

	var imageHash, snapshotID string
	if sealed {
		src, serr := h.resolveImageRef(c.Request.Context(), body)
		if serr != nil {
			freeOrder()
			if errors.Is(serr, errSnapshotOverridesImage) {
				c.JSON(http.StatusBadRequest, gin.H{"error": serr.Error()})
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": "sealed containers require an image or snapshot: " + serr.Error()})
			return
		}
		snapshotID = src.snapshotID
		imageHash, serr = registry.GetDigest(c.Request.Context(), src.image)
		if serr != nil {
			freeOrder()
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "sealed containers require the image to be present in the registry", "detail": serr.Error()})
			return
		}
		if snapshotID != "" {
			if status, cerr := checkSnapshotRunsImage(c.Request.Context(), src, imageHash); cerr != nil {
				freeOrder()
				if status == http.StatusBadRequest {
					c.JSON(status, gin.H{"error": cerr.Error()})
				} else {
					c.JSON(status, gin.H{"error": "sealed containers require the snapshot's images to be readable", "detail": cerr.Error()})
				}
				return
			}
		}
		if hasDirectImage(body) {
			pinned, perr := registry.PinRef(src.image, imageHash)
			if perr != nil {
				freeOrder()
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid image reference"})
				return
			}
			body, err = rewriteImage(body, pinned)
			if err != nil {
				freeOrder()
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
				return
			}
		}
	}

	modified, err := InjectOwner(body, "acct:"+p.AccountID)
	if err != nil {
		freeOrder()
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	modified, err = setAccountLabels(modified, map[string]string{
		billingLabel:   "account",
		principalLabel: p.Principal,
		keyLabel:       p.KeyID,
		orderLabel:     p.OrderID,
		rateLabel:      h.Account.Rate.String(),
	})
	if err != nil {
		freeOrder()
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if snapshotID != "" {
		modified, err = setCreateField(modified, "snapshot", snapshotID)
		if err != nil {
			freeOrder()
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
	}
	if sealed {
		issuerCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		issuer, issuerErr := h.SealIssuer(issuerCtx)
		ctxErr := issuerCtx.Err()
		cancel()
		if issuerErr != nil || ctxErr != nil {
			freeOrder()
			h.log.Warn("sealed issuer authentication failed", zap.Error(issuerErr), zap.Error(ctxErr), zap.String("order_id", p.OrderID))
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sealed issuer authentication unavailable"})
			return
		}
		modified, err = InjectSeal(modified, h.sealKey, imageHash, issuer)
		if err != nil {
			freeOrder()
			if strings.HasPrefix(err.Error(), "seal_id must be") || errors.Is(err, ErrCallerEnvKey) {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			h.log.Error("InjectSeal failed", zap.Error(err), zap.String("order_id", p.OrderID))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "seal initialization failed"})
			return
		}
	}

	c.Request.Body = io.NopCloser(bytes.NewReader(modified))
	c.Request.ContentLength = int64(len(modified))
	detached := c.Request.Clone(context.WithoutCancel(c.Request.Context()))
	upstream := httptest.NewRecorder()
	h.rp.ServeHTTP(upstream, detached)

	result := upstream.Result()
	respBytes := upstream.Body.Bytes()
	if sealed && result.StatusCode >= 200 && result.StatusCode < 300 {
		if stripped, serr := stripSealKey(respBytes); serr == nil {
			respBytes = stripped
		}
	}
	if result.StatusCode >= 200 && result.StatusCode < 300 {
		id := extractID(upstream.Body.Bytes())
		if id == "" {
			freeOrder()
			c.JSON(http.StatusBadGateway, gin.H{"error": "sandbox id missing from upstream response"})
			return
		}
		cpu, memGB := extractResources(upstream.Body.Bytes())
		rec := acctusage.Record{
			SandboxID: id, OrderID: p.OrderID, AccountID: p.AccountID,
			Principal: p.Principal, KeyID: p.KeyID, Rate: h.Account.Rate.String(),
			CPU: cpu, MemGB: memGB, DiskGB: extractDiskBytes(upstream.Body.Bytes()),
			CreatedAt: time.Now().Unix(),
		}
		if lerr := h.Account.Ledger.CreateWithRetry(context.WithoutCancel(c.Request.Context()), rec, 3, 100*time.Millisecond); lerr != nil {
			h.log.Error("acctusage: ledger create", zap.String("id", id), zap.Error(lerr))
		}
		led.SandboxID = id
		led.State = orderStateCreated
		ledBytes, _ := json.Marshal(led)
		for i := 0; i < 3; i++ {
			if i > 0 {
				select {
				case <-time.After(100 * time.Millisecond):
				case <-c.Request.Context().Done():
				}
			}
			setCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 2*time.Second)
			err := h.rdb.Set(setCtx, orderKey, string(ledBytes), 0).Err()
			cancel()
			if err == nil {
				break
			}
			h.log.Error("acctusage: order key write", zap.String("order", p.OrderID), zap.Error(err))
		}
	} else {
		freeOrder()
		if result.StatusCode == http.StatusBadRequest && saysNoAvailableRunners(respBytes) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "this provider has no room for another sandbox right now"})
			return
		}
	}

	if _, requestedPorts, _ := parsePublicPorts(modified); requestedPorts && result.StatusCode >= 200 && result.StatusCode < 300 {
		decorated, supported, derr := decoratePublicPorts(respBytes)
		if derr == nil && !supported {
			id := extractID(respBytes)
			if id != "" {
				ctx := context.WithoutCancel(c.Request.Context())
				if merr := h.Account.Ledger.MarkDeleteIntent(ctx, id); merr != nil {
					h.log.Error("acctusage: mark delete intent after dropped publicPorts", zap.String("id", id), zap.Error(merr))
				}
				delReq := httptest.NewRequest(http.MethodDelete, "/api/sandbox/"+id, nil).WithContext(ctx)
				deleted := httptest.NewRecorder()
				h.rp.ServeHTTP(deleted, delReq)
				if deleted.Code >= 300 && deleted.Code != http.StatusNotFound {
					h.log.Error("account route: a sandbox that came back without its publicPorts could not be deleted; it is stopped as the sandbox of a closed order",
						zap.String("id", id), zap.Int("status", deleted.Code))
				}
				led.SandboxID = id
				led.State = orderStateClosed
				led.ClosedAt = time.Now().Unix()
				ledBytes, _ := json.Marshal(led)
				setCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				if err := h.rdb.Set(setCtx, orderKey, string(ledBytes), 0).Err(); err != nil {
					h.log.Error("acctusage: order key write after dropped publicPorts", zap.String("id", id), zap.Error(err))
				}
				cancel()
				h.log.Error("publicPorts requested but Daytona backend dropped the field — fork images not deployed?", zap.String("id", id))
				c.JSON(http.StatusBadGateway, gin.H{
					"error": "publicPorts is not supported by this provider's Daytona backend; the sandbox was not started",
				})
				return
			}
		}
		if derr == nil {
			respBytes = decorated
		}
	}

	for k, vs := range result.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vs {
			c.Writer.Header().Add(k, v)
		}
	}
	c.Writer.Header().Set("Content-Length", strconv.Itoa(len(respBytes)))
	c.Writer.WriteHeader(result.StatusCode)
	c.Writer.Write(respBytes) //nolint:errcheck
}

const (
	orderStateInFlight = "inflight"
	orderStateCreated  = "created"
	orderStateClosed   = "closed"
)

type orderLedger struct {
	OrderID   string `json:"order_id"`
	AccountID string `json:"account_id"`
	Principal string `json:"principal_id"`
	KeyID     string `json:"key_id"`
	Rate      string `json:"rate"`
	SandboxID string `json:"sandbox_id"`
	CreatedAt int64  `json:"created_at"`
	ClosedAt  int64  `json:"closed_at"`
	State     string `json:"state"`
}

func (h *Handler) returnExistingAccountSandbox(c *gin.Context, led orderLedger, p accountPayload) {
	sb, err := h.dtona.GetSandbox(c.Request.Context(), led.SandboxID)
	if err != nil || !billingmode.IsAccount(sb.Labels) ||
		sb.Labels[ownerLabel] != "acct:"+p.AccountID || sb.Labels[orderLabel] != led.OrderID {
		c.JSON(http.StatusConflict, gin.H{"error": "order_closed"})
		return
	}
	c.JSON(http.StatusOK, sb)
}

func (h *Handler) accountList(c *gin.Context) {
	p, err := appPayload(c)
	if err != nil || p.AccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid app payload"})
		return
	}
	sandboxes, err := h.dtona.ListSandboxes(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream error"})
		return
	}
	want := "acct:" + p.AccountID
	var out []daytona.Sandbox
	for _, s := range sandboxes {
		recordOwns := false
		if rec, rerr := h.Account.Ledger.Get(c.Request.Context(), s.ID); rerr == nil {
			recordOwns = rec.AccountID == p.AccountID
		}
		if billingmode.IsAccountSandbox(s.Labels, recordOwns) && (s.Labels[ownerLabel] == want || recordOwns) {
			out = append(out, s)
		}
	}
	c.JSON(http.StatusOK, out)
}

func (h *Handler) accountSandboxFor(c *gin.Context, id string) (accountPayload, *daytona.Sandbox, bool) {
	p, err := appPayload(c)
	if err != nil || p.AccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid app payload"})
		return p, nil, false
	}
	sb, err := h.dtona.GetSandbox(c.Request.Context(), id)
	if errors.Is(err, daytona.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "sandbox not found"})
		return p, nil, false
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: sandbox lookup failed"})
		return p, nil, false
	}
	// Found by its name: another sandbox than the one the caller has in mind.
	if sb.ID != id {
		c.JSON(http.StatusNotFound, gin.H{"error": "sandbox not found"})
		return p, nil, false
	}
	recordOwns := false
	rec, rerr := h.Account.Ledger.Get(c.Request.Context(), id)
	if rerr == nil {
		recordOwns = rec.AccountID == p.AccountID
	} else if !acctusage.Absent(rerr) && !billingmode.IsAccount(sb.Labels) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: billing state unreadable"})
		return p, nil, false
	}
	if !billingmode.IsAccountSandbox(sb.Labels, recordOwns) || sb.Labels[ownerLabel] != "acct:"+p.AccountID && !recordOwns {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return p, nil, false
	}
	return p, sb, true
}

func (h *Handler) accountSSHAccess(c *gin.Context) {
	if c.Request.Method != http.MethodPost {
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "ssh-access requires POST"})
		return
	}
	id := c.Param("id")
	_, sb, ok := h.accountSandboxFor(c, id)
	if !ok {
		return
	}
	if sealBlocksAccess(sb) {
		c.JSON(http.StatusForbidden, gin.H{"error": "sealed sandbox: SSH access not allowed"})
		return
	}
	h.grantSSHAccess(c, id)
}

func (h *Handler) accountToolbox(c *gin.Context) {
	id := c.Param("id")
	_, sb, ok := h.accountSandboxFor(c, id)
	if !ok {
		return
	}
	if sealBlocksAccess(sb) {
		c.JSON(http.StatusForbidden, gin.H{"error": "sealed sandbox: external access not allowed"})
		return
	}
	if c.Request.Header.Get("Upgrade") != "" || strings.Contains(strings.ToLower(c.Request.Header.Get("Connection")), "upgrade") {
		c.JSON(http.StatusForbidden, gin.H{"error": "upgrades are not available on the account route"})
		return
	}
	h.forward(c)
}

func (h *Handler) forwardAccount(c *gin.Context) gin.ResponseWriter {
	upstream := httptest.NewRecorder()
	h.rp.ServeHTTP(upstream, c.Request)
	result := upstream.Result()
	for k, vs := range result.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vs {
			c.Writer.Header().Add(k, v)
		}
	}
	body := upstream.Body.Bytes()
	c.Writer.Header().Set("Content-Length", strconv.Itoa(len(body)))
	c.Writer.WriteHeader(result.StatusCode)
	c.Writer.Write(body) //nolint:errcheck
	return c.Writer
}

func (h *Handler) dispatchAccountAction(c *gin.Context) bool {
	if !isAppRequest(c) {
		return false
	}
	action := c.Param("action")
	switch action {
	case "/start":
		h.accountStart(c)
	case "/stop":
		h.accountStop(c)
	case "/archive":
		h.accountArchive(c)
	case "/ssh-access":
		h.accountSSHAccess(c)
	default:
		c.JSON(http.StatusForbidden, gin.H{"error": "account route does not serve this action"})
	}
	return true
}

func (h *Handler) accountStart(c *gin.Context) {
	id, began := c.Param("id"), h.Account.Starts.Began()
	done, ok := h.accountTurn(c, id)
	if !ok {
		return
	}
	defer done()
	p, sb, ok := h.accountSandboxFor(c, id)
	if !ok {
		return
	}
	storedRate := sb.Labels[rateLabel]
	orderKey := sb.Labels[orderLabel]
	if rec, rerr := h.Account.Ledger.Get(c.Request.Context(), id); rerr == nil {
		storedRate = rec.Rate
		if orderKey == "" {
			orderKey = rec.OrderID
		}
	}
	order, found, orderErr := h.Account.Ledger.OrderState(c.Request.Context(), orderKey)
	if orderErr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: billing state unreadable"})
		return
	}
	if found && order.State == orderStateClosed {
		c.JSON(http.StatusConflict, gin.H{"error": "order_closed"})
		return
	}
	if h.accountStale(c.Request.Context()) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: broker unreachable"})
		return
	}
	if p.Rate == nil || p.Rate.String() != storedRate {
		stored := parseRateLabel(storedRate)
		h.answerAccountRateConflict(c, stored)
		return
	}
	// The stop that this start ends may still wait here. It is taken back before the runtime has the start:
	// afterwards a failure would leave it to stop what was started. The note comes first, so that the answer
	// to a report cannot bring another one in between.
	ctx := context.WithoutCancel(c.Request.Context())
	refused := h.Account.Starts.Sent(id, began)
	putBack, err := settler.TakeAccountStop(ctx, h.rdb, id)
	if err != nil {
		refused()
		h.log.Error("account start: the stop that waits could not be taken back", zap.String("id", id), zap.Error(err))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: billing state unreadable"})
		return
	}
	h.forwardAccount(c)
	if startRefused(c.Writer.Status()) {
		refused()
		if err := putBack(ctx); err != nil {
			h.log.Warn("account start: refused, and the stop that waited could not be put back; the next report's answer brings it again", zap.String("id", id), zap.Error(err))
		}
		return
	}
	if h.Usage != nil {
		go h.Usage.OnStarted(ctx, sb.ID)
	}
}

// A 5xx other than 503 can hide a start that the runtime took.
func startRefused(status int) bool {
	return status == http.StatusServiceUnavailable || status/100 != 2 && status < 500
}

// accountTurn waits until nothing else is asked of the runtime for this
// sandbox. It comes before any look at the sandbox, or a request whose look
// takes longer would be overtaken by the next. A caller who gave up meanwhile
// is no longer served.
func (h *Handler) accountTurn(c *gin.Context, id string) (done func(), ok bool) {
	ctx := c.Request.Context()
	done, err := h.Account.Turns.Lock(ctx, id)
	if err == nil && ctx.Err() != nil {
		done()
		err = ctx.Err()
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "account route temporarily unavailable: another action of this sandbox is under way"})
		return nil, false
	}
	return done, true
}

func (h *Handler) accountStop(c *gin.Context) {
	id := c.Param("id")
	done, ok := h.accountTurn(c, id)
	if !ok {
		return
	}
	defer done()
	if _, _, ok := h.accountSandboxFor(c, id); !ok {
		return
	}
	h.forwardAccount(c)
}

func (h *Handler) accountArchive(c *gin.Context) {
	id := c.Param("id")
	done, ok := h.accountTurn(c, id)
	if !ok {
		return
	}
	defer done()
	if _, _, ok := h.accountSandboxFor(c, id); !ok {
		return
	}
	h.forwardAccount(c)
}

func (h *Handler) accountGet(c *gin.Context) {
	id := c.Param("id")
	if _, _, ok := h.accountSandboxFor(c, id); !ok {
		return
	}
	h.forwardAccount(c)
}

func (h *Handler) accountDelete(c *gin.Context) {
	id := c.Param("id")
	done, ok := h.accountTurn(c, id)
	if !ok {
		return
	}
	defer done()
	if _, _, ok := h.accountSandboxFor(c, id); !ok {
		return
	}
	h.forwardAccount(c)
	if c.Writer.Status() >= 200 && c.Writer.Status() < 300 {
		ctx := context.WithoutCancel(c.Request.Context())
		if _, err := h.Account.Ledger.Get(ctx, id); err == nil {
			if err := h.Account.Ledger.MarkDeleteIntent(ctx, id); err != nil {
				h.log.Error("acctusage: mark delete intent", zap.String("id", id), zap.Error(err))
			}
		}
	}
}

func extractOrderIDFromPayload(p accountPayload) string { return p.OrderID }

func parseRateLabel(v string) AccountRate {
	parts := strings.Split(v, ":")
	if len(parts) != 3 {
		return AccountRate{}
	}
	var r AccountRate
	r.CPUKSecMicros, _ = strconv.ParseInt(parts[0], 10, 64)
	r.MemGBKSecMicros, _ = strconv.ParseInt(parts[1], 10, 64)
	r.DiskGBKMinMicros, _ = strconv.ParseInt(parts[2], 10, 64)
	return r
}

func extractDiskBytes(body []byte) int {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return 0
	}
	d, _ := m["disk"].(float64)
	return int(d)
}

func providerAnswerTexts(body []byte) []string {
	var probe struct {
		Message json.RawMessage `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return nil
	}
	var out []string
	for _, raw := range [][]byte{probe.Message, probe.Error} {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		var one string
		if json.Unmarshal(trimmed, &one) == nil {
			out = append(out, one)
			continue
		}
		var list []string
		if json.Unmarshal(trimmed, &list) == nil {
			out = append(out, list...)
		}
	}
	return out
}

func saysNoAvailableRunners(body []byte) bool {
	for _, text := range providerAnswerTexts(body) {
		if strings.HasPrefix(text, "No available runners") {
			return true
		}
	}
	return false
}
