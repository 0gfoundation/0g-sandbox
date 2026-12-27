package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accounthttp"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

func dedupWindow() time.Duration {
	secs, err := strconv.ParseInt(env("ALERT_DEDUP_WINDOW_SECS", "300"), 10, 64)
	if err != nil || secs < 0 {
		secs = 300
	}
	return time.Duration(secs) * time.Second
}

func env(key, dflt string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return dflt
}

func envOrFunc(getenv func(string) string, key, dflt string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return dflt
}

var loopAlerter alert.Alerter

var startupCallTimeout = 30 * time.Second

func startupCall(ctx context.Context, log *zap.Logger, name string, fn func(context.Context) error) error {
	log.Info(name)
	callCtx, cancel := context.WithTimeout(ctx, startupCallTimeout)
	defer cancel()
	if err := fn(callCtx); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

type brokerApp struct {
	broker         *acctbroker.Broker
	httpAccounts   *accounthttp.Client
	srv            *http.Server
	listener       net.Listener
	addr           string
	store          *acctbroker.SQLiteStore
	dialer         *acctbroker.ChainOwnerReader
	tlsOn          bool
	restoreGlobals func()
}

func (a *brokerApp) CloseStores() error {
	var first error
	if a.dialer != nil {
		if err := a.dialer.Close(); err != nil && first == nil {
			first = err
		}
	}
	if a.store != nil {
		if err := a.store.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (a *brokerApp) serve() error {
	if a.tlsOn {
		return a.srv.ServeTLS(a.listener, "", "")
	}
	return a.srv.Serve(a.listener)
}

func main() {
	log := zap.Must(zap.NewProduction())
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	app, err := startupBroker(ctx, log, os.Getenv)
	if err != nil {
		log.Fatal("startup failed", zap.Error(err))
	}
	defer func() {
		if err := app.CloseStores(); err != nil {
			log.Warn("store close", zap.Error(err))
		}
	}()

	broker := app.broker
	log.Info("acctbroker listening",
		zap.String("addr", app.addr), zap.String("app_id", broker.AppID),
		zap.String("signer", broker.SignerAddress.Hex()))

	var passWG passTracker
	go refreshLoop(ctx, broker, log, &passWG)
	go func() { broker.FollowFeed(ctx, feedPass{&passWG}) }()
	go runAccountPass(ctx, log, time.Minute, "reaper", func(c context.Context) error { return broker.ReapPlacingOrders(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "outbox", func(c context.Context) error { return broker.DrainOutbox(c, 1000) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "deletes", func(c context.Context) error { return broker.ProcessProviderDeletes(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "triples", func(c context.Context) error { return broker.RefreshOpenOrderTriples(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "cleanup", func(c context.Context) error { return broker.CleanOldRows(c) }, &passWG)
	stopWarn := startMockWarnLoop(ctx, log, mockTeeSet(os.Getenv), time.Minute)
	defer stopWarn()

	serveErr := make(chan error, 1)
	go func() { serveErr <- app.serve() }()
	go app.keepRegistered(ctx, log)

	select {
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			log.Fatal("listen", zap.Error(err))
		}
	case <-ctx.Done():
		log.Info("shutting down on signal")
		stopWarn()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := app.srv.Shutdown(shutdownCtx); err != nil {
			log.Warn("graceful shutdown failed", zap.Error(err))
		}
		cancel()
		<-serveErr
		passWG.close(10 * time.Second)
	}
}

func mockTeeSet(getenv func(string) string) bool {
	return getenv("MOCK_TEE") != ""
}

func startupBroker(ctx context.Context, log *zap.Logger, getenv func(string) string) (app *brokerApp, err error) {
	restoreGlobals := zap.ReplaceGlobals(log)
	defer func() {
		if err != nil {
			restoreGlobals()
		}
	}()
	appID := envOrFunc(getenv, "BROKER_APP_ID", "")
	if appID == "" {
		return nil, errors.New("BROKER_APP_ID is required")
	}
	port := envOrFunc(getenv, "PORT", "8080")
	dbPath := envOrFunc(getenv, "DB_PATH", "./acctbroker.db")
	mockTee := mockTeeSet(getenv)

	chainID, err := strconv.ParseInt(envOrFunc(getenv, "CHAIN_ID", "16602"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("bad CHAIN_ID: %w", err)
	}
	if err := mockModeStartupError(mockTee, chainID); err != nil {
		return nil, err
	}
	if chainID == 16661 && envOrFunc(getenv, "ACCOUNT_FAKE_FILE", "") != "" {
		return nil, errors.New("ACCOUNT_FAKE_FILE is not allowed on mainnet (CHAIN_ID 16661)")
	}

	var key *ecdsa.PrivateKey
	var signerAddress common.Address
	var certPEMKey tls.Certificate
	if mockTee {
		var appKey *tee.AppKey
		if err := startupCall(ctx, log, "asking tapp for the app key", func(c context.Context) error {
			var e error
			appKey, e = tee.Get(c)
			return e
		}); err != nil {
			return nil, err
		}
		key, err = crypto.HexToECDSA(appKey.PrivateKeyHex)
		if err != nil {
			return nil, fmt.Errorf("bad MOCK_APP_PRIVATE_KEY: %w", err)
		}
		signerAddress = crypto.PubkeyToAddress(key.PublicKey)
	} else {
		if backendName := envOrFunc(getenv, "BACKEND_APP_NAME", ""); backendName != appID {
			return nil, errors.New("BACKEND_APP_NAME must equal BROKER_APP_ID in production")
		}
		if envOrFunc(getenv, "BACKEND_TAPP_SOCKET", "") == "" {
			return nil, errors.New("BACKEND_TAPP_SOCKET is required in production")
		}
		rpcURL := envOrFunc(getenv, "RPC_URL", "")
		if rpcURL == "" {
			return nil, errors.New("RPC_URL is required in production")
		}
		registry := envOrFunc(getenv, "TAPP_REGISTRY", "")
		if registry == "" {
			return nil, errors.New("TAPP_REGISTRY is required in production")
		}
		var pk *tee.ProviderKey
		if err := startupCall(ctx, log, "asking tapp for the app key", func(c context.Context) error {
			var e error
			pk, e = tee.GetProviderKey(c)
			return e
		}); err != nil {
			return nil, err
		}
		key, err = crypto.HexToECDSA(pk.PrivateKeyHex)
		if err != nil {
			return nil, err
		}
		signerAddress = pk.Address
		if err := startupCall(ctx, log, "asking tapp for the app TLS certificate", func(c context.Context) error {
			var e error
			certPEMKey, e = tee.AppTLSCertificate(c, appID)
			return e
		}); err != nil {
			return nil, err
		}
	}
	registry := envOrFunc(getenv, "TAPP_REGISTRY", "")
	rpcURL := envOrFunc(getenv, "RPC_URL", "")

	store, err := acctbroker.OpenSQLite(dbPath)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			store.Close()
		}
	}()
	if err = store.Migrate(); err != nil {
		return nil, err
	}

	var resolver appauth.Resolver
	var codeReader acctbroker.CodeReader
	if mockTee {
		resolver, err = appauth.NewStaticResolver(envOrFunc(getenv, "APP_SIGNERS", ""))
		if err != nil {
			return nil, fmt.Errorf("bad APP_SIGNERS: %w", err)
		}
	} else {
		teeResolver := acctbroker.NewTeeResolver(chainID, registry)
		resolver, codeReader = teeResolver, acctbroker.NewTeeCodeReader(teeResolver, time.Now)
	}

	var owners acctbroker.OwnerReader
	var dialer *acctbroker.ChainOwnerReader
	if rpcURL != "" && registry != "" {
		if err := startupCall(ctx, log, "dialing the chain", func(c context.Context) error {
			var e error
			dialer, e = acctbroker.NewChainOwnerReader(c, rpcURL, registry)
			return e
		}); err != nil {
			return nil, err
		}
		owners = dialer
	} else if !mockTee {
		return nil, errors.New("RPC_URL and TAPP_REGISTRY are required in production")
	}

	fakePath := envOrFunc(getenv, "ACCOUNT_FAKE_FILE", "")
	accountURL := envOrFunc(getenv, "ACCOUNT_URL", "")
	if (fakePath == "") == (accountURL == "") {
		return nil, errors.New("exactly one of ACCOUNT_URL and ACCOUNT_FAKE_FILE is required")
	}
	accountKind := acctbroker.AccountKindService
	if fakePath != "" {
		accountKind = acctbroker.AccountKindStandIn
	}
	if err = store.SettleAccountKind(ctx, dbPath, accountKind); err != nil {
		return nil, err
	}
	usageKeepDays, err := parseUsageKeepDays(envOrFunc(getenv, "USAGE_KEEP_DAYS", "30"))
	if err != nil {
		return nil, err
	}
	var accounts acctbroker.AccountClient
	var httpAccounts *accounthttp.Client
	if fakePath != "" {
		accounts, err = accountfake.Load(fakePath)
		if err != nil {
			return nil, err
		}
	} else {
		httpAccounts, err = accounthttp.New(accounthttp.Config{
			URL: accountURL, AllowHTTP: mockTee, Key: key, AppID: appID, Now: time.Now,
		})
		if err != nil {
			return nil, fmt.Errorf("bad ACCOUNT_URL: %w", err)
		}
		accounts = httpAccounts
	}
	var maxItemAge, accountStaleSecs int64
	if raw := envOrFunc(getenv, "ACCOUNT_MAX_ITEM_AGE_SECS", ""); raw != "" {
		maxItemAge, err = parseAccountSeconds("ACCOUNT_MAX_ITEM_AGE_SECS", raw, 3600, 2592000)
		if err != nil {
			return nil, err
		}
	}
	if raw := envOrFunc(getenv, "ACCOUNT_STALE_SECS", ""); raw != "" {
		accountStaleSecs, err = parseAccountSeconds("ACCOUNT_STALE_SECS", raw, 600, 604800)
		if err != nil {
			return nil, err
		}
	}
	var identityMaxAgeSecs int64
	if raw := envOrFunc(getenv, "IDENTITY_MAX_AGE_SECS", ""); raw != "" {
		identityMaxAgeSecs, err = parseAccountSeconds("IDENTITY_MAX_AGE_SECS", raw, 0, 604800)
		if err != nil {
			return nil, err
		}
	} else {
		identityMaxAgeSecs = acctbroker.IdentityMaxAgeSecsDefault
	}

	alerter := alert.NewWebhook(envOrFunc(getenv, "ALERT_WEBHOOK_URL", ""), appID, nil, dedupWindow(), log)
	loopAlerter = alerter
	if envOrFunc(getenv, "ALERT_WEBHOOK_URL", "") != "" {
		log.Info("alert webhook configured", zap.Duration("dedup", dedupWindow()))
	} else {
		log.Info("alert webhook not configured — alerts go to logs only")
	}

	approvedPath := envOrFunc(getenv, "APPROVED_CODE_FILE", "")
	approved, err := loadApprovedCode(approvedPath, mockTee)
	if err != nil {
		return nil, err
	}
	autoAdmit, err := strconv.ParseBool(envOrFunc(getenv, "AUTO_ADMIT", "false"))
	if err != nil {
		return nil, fmt.Errorf("bad AUTO_ADMIT: %w", err)
	}
	admins, err := parseAdminAddresses(envOrFunc(getenv, "ADMIN_ADDRESSES", ""))
	if err != nil {
		return nil, err
	}
	granteeApps, err := parseGranteeApps(envOrFunc(getenv, "GRANTEE_APPS", ""))
	if err != nil {
		return nil, err
	}

	broker := acctbroker.NewBroker(
		store, appID,
		resolver, owners,
		&acctbroker.HTTPInfoClient{Pinned: !mockTee},
		accounts,
		time.Now,
	)
	broker.UsageKeepDays = usageKeepDays
	if maxItemAge > 0 {
		broker.MaxItemAge = maxItemAge
	}
	if accountStaleSecs > 0 {
		broker.AccountStaleSecs = accountStaleSecs
	}
	broker.IdentityMaxAgeSecs = identityMaxAgeSecs
	broker.Approved = approved
	broker.CodeReader = codeReader
	broker.CodeUnchecked = mockTee
	broker.AutoAdmit = autoAdmit
	broker.AdminAddresses = admins
	broker.SetGranteeApps(granteeApps)
	broker.SetKeys(key, signerAddress)
	broker.SetAlerter(alerter)
	broker.SetNonces(acctbroker.NewAppNonceStore(store), acctbroker.NewUserNonceStore(store))
	broker.SetOrderIDs(uuid.NewString)
	if mockTee {
		broker.SetInsecureListings(true)
	}
	gateway := acctbroker.NewGateway(key, appID, !mockTee)
	gateway.SetPinSource(broker.PinsForRoute)
	broker.SetGateway(gateway)
	if err = broker.RejudgeStoredCode(ctx); err != nil {
		return nil, err
	}

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           broker.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		// Over HTTP/2 the limits above end a stream, not a connection that takes no byte.
		HTTP2: &http.HTTP2Config{WriteByteTimeout: 30 * time.Second},
	}
	if !mockTee {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: newTLSChoice(envOrFunc(getenv, "TLS_CERT_FILE", ""), certPEMKey, log, time.Now).certificate}
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return nil, err
	}
	return &brokerApp{broker: broker, httpAccounts: httpAccounts, srv: srv, listener: ln, addr: ln.Addr().String(), store: store, dialer: dialer, tlsOn: !mockTee, restoreGlobals: restoreGlobals}, nil
}

type passTracker struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	closed bool
}

func (p *passTracker) begin() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.wg.Add(1)
	return true
}

func (p *passTracker) end() {
	p.wg.Done()
}

func (p *passTracker) close(cap time.Duration) {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(cap):
	}
}

func recoverPass(log *zap.Logger, name string, body func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("background pass panicked; it continues on its next tick",
				zap.String("pass", name), zap.Any("panic", r))
			if loopAlerter != nil {
				loopAlerter.Notify(context.Background(), "background_pass_panic", alert.SeverityCritical,
					"a background pass panicked and continues on its next tick",
					map[string]any{"pass": name, "panic": fmt.Sprint(r)})
			}
		}
	}()
	body()
}

var (
	listingRefreshEvery    = 10 * time.Minute
	listingRetryEvery      = time.Minute
	registrationAlertEvery = time.Hour
	registrationLogEvery   = 10 * time.Minute
)

func parseAccountSeconds(setting, raw string, min, max int64) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("bad %s: it must be a whole number from %d to %d", setting, min, max)
	}
	return n, nil
}

func (a *brokerApp) keepRegistered(ctx context.Context, log *zap.Logger) {
	if a.httpAccounts == nil {
		return
	}
	c := a.httpAccounts
	var waitsFor string
	var saidAt time.Time
	c.OnWaiting = func(err error, again time.Duration) {
		if err.Error() == waitsFor && time.Since(saidAt) < registrationLogEvery {
			return
		}
		waitsFor, saidAt = err.Error(), time.Now()
		log.Warn("not registered with the account service yet", zap.Error(err), zap.Duration("again_in", again))
	}
	c.OnRegistered = func(product string, scopes []string) {
		waitsFor = ""
		log.Info("registered with the account service", zap.String("product", product),
			zap.Strings("scopes", scopes))
	}
	var lastAlert time.Time
	c.KeepRegistered(ctx, func(status int, code, message string) {
		now := time.Now()
		if !lastAlert.IsZero() && now.Sub(lastAlert) < registrationAlertEvery {
			return
		}
		lastAlert = now
		if a.broker.Alerter == nil {
			return
		}
		a.broker.Alerter.Notify(context.Background(), alert.KindAccountRegistrationRefused,
			alert.SeverityCritical, "the account service refuses the broker's registration",
			map[string]any{"status": status, "code": code, "message": message})
	})
}

func refreshLoop(ctx context.Context, b *acctbroker.Broker, log *zap.Logger, wg *passTracker) {
	go runListingPass(ctx, log, listingRefreshEvery, "listings", b.RefreshListings, wg, true)
	go runListingPass(ctx, log, listingRetryEvery, "listing-retry", b.RefreshFailingListings, wg, true)
	go runListingPass(ctx, log, listingRetryEvery, "strangers", b.RefreshStrangers, wg, true)
}

func loadApprovedCode(path string, mockTee bool) (*appcode.List, error) {
	if mockTee {
		return nil, nil
	}
	if path == "" {
		return nil, errors.New("APPROVED_CODE_FILE is required in production")
	}
	list, err := appcode.LoadList(path)
	if err != nil {
		return nil, err
	}
	return list, nil
}

func parseAdminAddresses(raw string) ([]common.Address, error) {
	out := []common.Address{}
	if raw == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !common.IsHexAddress(part) {
			return nil, fmt.Errorf("bad ADMIN_ADDRESSES entry %q", part)
		}
		out = append(out, common.HexToAddress(part))
	}
	return out, nil
}

func parseGranteeApps(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, errors.New("GRANTEE_APPS names an empty app id")
		}
		if seen[part] {
			return nil, fmt.Errorf("GRANTEE_APPS names %q twice", part)
		}
		seen[part] = true
		out = append(out, part)
	}
	return out, nil
}

func runListingPass(ctx context.Context, log *zap.Logger, every time.Duration, name string, pass func(context.Context) error, wg *passTracker, atOnce bool) {
	t := time.NewTicker(every)
	defer t.Stop()
	fire := func() {
		if !wg.begin() {
			return
		}
		recoverPass(log, name, func() {
			if err := pass(ctx); err != nil {
				log.Warn("listing pass failed", zap.String("pass", name), zap.Error(err))
			}
		})
		wg.end()
	}
	if atOnce {
		go fire()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fire()
		}
	}
}

type feedPass struct {
	t *passTracker
}

func (f feedPass) Begin() bool { return f.t.begin() }

func (f feedPass) End() { f.t.end() }

func runAccountPass(ctx context.Context, log *zap.Logger, every time.Duration, name string, pass func(context.Context) error, wg *passTracker) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c, cancel := context.WithTimeout(ctx, 50*time.Second)
			if !wg.begin() {
				cancel()
				return
			}
			recoverPass(log, name, func() {
				if err := pass(c); err != nil {
					log.Warn("account pass failed", zap.String("pass", name), zap.Error(err))
				}
			})
			wg.end()
			cancel()
		}
	}
}

func mockModeStartupError(mockTee bool, chainID int64) error {
	if mockTee && chainID == 16661 {
		return errors.New("MOCK_TEE is not allowed on mainnet (CHAIN_ID 16661)")
	}
	return nil
}

const (
	usageKeepDaysMin = 7
	usageKeepDaysMax = 3650
)

func parseUsageKeepDays(raw string) (int, error) {
	days, err := strconv.Atoi(raw)
	if err != nil || days < usageKeepDaysMin || days > usageKeepDaysMax {
		return 0, fmt.Errorf("bad USAGE_KEEP_DAYS %q: a whole number of days from %d to %d", raw, usageKeepDaysMin, usageKeepDaysMax)
	}
	return days, nil
}

func startMockWarnLoop(ctx context.Context, log *zap.Logger, mockTee bool, interval time.Duration) func() {
	if !mockTee {
		return func() {}
	}
	warnCtx, cancel := context.WithCancel(ctx)
	go func() {
		log.Warn("mock TEE mode")
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-warnCtx.Done():
				return
			case <-t.C:
				log.Warn("mock TEE mode")
			}
		}
	}()
	return cancel
}
