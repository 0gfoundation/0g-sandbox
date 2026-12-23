package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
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
	go runAccountPass(ctx, log, time.Minute, "feed", func(c context.Context) error { return broker.PollFeed(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "reaper", func(c context.Context) error { return broker.ReapPlacingOrders(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "outbox", func(c context.Context) error { return broker.DrainOutbox(c, 1000) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "deletes", func(c context.Context) error { return broker.ProcessProviderDeletes(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "triples", func(c context.Context) error { return broker.RefreshOpenOrderTriples(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "cleanup", func(c context.Context) error { return broker.CleanOldRows(c) }, &passWG)
	stopWarn := startMockWarnLoop(ctx, log, mockTeeSet(os.Getenv), time.Minute)
	defer stopWarn()

	serveErr := make(chan error, 1)
	go func() { serveErr <- app.serve() }()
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
	if mockTee {
		resolver, err = appauth.NewStaticResolver(envOrFunc(getenv, "APP_SIGNERS", ""))
		if err != nil {
			return nil, fmt.Errorf("bad APP_SIGNERS: %w", err)
		}
	} else {
		resolver = acctbroker.NewTeeResolver(chainID, registry)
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
	if fakePath == "" {
		return nil, errors.New("ACCOUNT_FAKE_FILE is required this round")
	}
	usageKeepDays, err := parseUsageKeepDays(envOrFunc(getenv, "USAGE_KEEP_DAYS", "30"))
	if err != nil {
		return nil, err
	}
	accounts, err := accountfake.Load(fakePath)
	if err != nil {
		return nil, err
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

	broker := acctbroker.NewBroker(
		store, appID, chainID, registry,
		resolver, owners,
		&acctbroker.HTTPInfoClient{Pinned: !mockTee},
		accounts,
		time.Now,
	)
	broker.UsageKeepDays = usageKeepDays
	broker.Approved = approved
	broker.CodeUnchecked = mockTee
	broker.AutoAdmit = autoAdmit
	broker.AdminAddresses = admins
	broker.SetKeys(key, signerAddress)
	broker.SetAlerter(alerter)
	broker.SetNonces(acctbroker.NewAppNonceStore(store), acctbroker.NewUserNonceStore(store))
	broker.SetOrderIDs(uuid.NewString)
	if mockTee {
		broker.SetInsecureListings(true)
	}
	gateway := acctbroker.NewGateway(key, appID, !mockTee)
	gateway.SetPinSource(broker.PinsFor)
	broker.SetGateway(gateway)
	if err = broker.RejudgeStoredCode(ctx); err != nil {
		return nil, err
	}

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           broker.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	if !mockTee {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: newTLSChoice(getenv, key, certPEMKey, log, time.Now).certificate}
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return nil, err
	}
	return &brokerApp{broker: broker, srv: srv, listener: ln, addr: ln.Addr().String(), store: store, dialer: dialer, tlsOn: !mockTee, restoreGlobals: restoreGlobals}, nil
}

// tlsChoice serves the certificate of TLS_CERT_FILE while its leaf belongs
// to the attested key and is valid, and the attested app certificate at all
// other times. Callers pin the key, so either certificate works for them.
type tlsChoice struct {
	chain  *tls.Certificate
	leaf   *x509.Certificate
	app    tls.Certificate
	now    func() time.Time
	mu     sync.Mutex
	served bool
}

func newTLSChoice(getenv func(string) string, key *ecdsa.PrivateKey, app tls.Certificate, log *zap.Logger, now func() time.Time) *tlsChoice {
	choice := &tlsChoice{app: app, now: now}
	if path := envOrFunc(getenv, "TLS_CERT_FILE", ""); path != "" {
		choice.takeChainFromFile(path, key, log, now)
	}
	return choice
}

func (c *tlsChoice) takeChainFromFile(path string, key *ecdsa.PrivateKey, log *zap.Logger, now func() time.Time) {
	chain, why := readTLSChain(path, key)
	if why != "" {
		log.Warn("not serving the TLS_CERT_FILE chain; the app certificate is served instead", zap.String("reason", why), zap.String("file", path))
		return
	}
	leaf, err := x509.ParseCertificate(chain.Certificate[0])
	if err != nil {
		log.Warn("not serving the TLS_CERT_FILE chain; the app certificate is served instead", zap.String("reason", err.Error()), zap.String("file", path))
		return
	}
	at := now()
	why = chainValidity(leaf, at)
	if why != "" {
		log.Warn("not serving the TLS_CERT_FILE chain; the app certificate is served instead", zap.String("reason", why), zap.String("file", path))
		return
	}
	log.Info("serving the TLS_CERT_FILE chain", zap.String("file", path), zap.Time("expires", leaf.NotAfter))
	c.chain = &chain
	c.leaf = leaf
}

func chainValidity(leaf *x509.Certificate, at time.Time) string {
	if at.Before(leaf.NotBefore) {
		return "the chain is not valid yet"
	}
	if at.After(leaf.NotAfter) {
		return "the chain is expired"
	}
	return ""
}

func (c *tlsChoice) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chain == nil {
		return &c.app, nil
	}
	if why := chainValidity(c.leaf, c.now()); why != "" {
		if c.served {
			c.served = false
			zap.L().Warn("the TLS_CERT_FILE chain stopped holding; the app certificate is served again", zap.String("reason", why))
		}
		return &c.app, nil
	}
	c.served = true
	return c.chain, nil
}

// readTLSChain turns the file's certificate chain into the pair the server
// can serve, with the attested key as its private key.
func readTLSChain(path string, key *ecdsa.PrivateKey) (tls.Certificate, string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return tls.Certificate{}, "the file cannot be read: " + err.Error()
	}
	rest := raw
	certs := []byte{}
	found := false
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		certs = append(certs, pem.EncodeToMemory(block)...)
		found = true
	}
	if !found {
		return tls.Certificate{}, "the file is not a PEM chain"
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "the attested key cannot be written: " + err.Error()
	}
	pair, err := tls.X509KeyPair(certs, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		return tls.Certificate{}, "the leaf was not issued for the attested key"
	}
	return pair, ""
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
	listingRefreshEvery = 10 * time.Minute
	listingRetryEvery   = time.Minute
)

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
