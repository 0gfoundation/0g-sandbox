package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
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

var loopAlerter alert.Alerter

func main() {
	log := zap.Must(zap.NewProduction())
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	appID := env("BROKER_APP_ID", "")
	if appID == "" {
		log.Fatal("BROKER_APP_ID is required")
	}
	port := env("PORT", "8080")
	dbPath := env("DB_PATH", "./acctbroker.db")
	mockTee := env("MOCK_TEE", "") == "true"

	appKey, err := tee.Get(ctx)
	if err != nil {
		log.Fatal("failed to retrieve app signing key", zap.Error(err))
	}
	key, err := crypto.HexToECDSA(appKey.PrivateKeyHex)
	if err != nil {
		log.Fatal("bad app private key", zap.Error(err))
	}
	signerAddress := crypto.PubkeyToAddress(key.PublicKey)

	chainID, err := strconv.ParseInt(env("CHAIN_ID", "16602"), 10, 64)
	if err != nil {
		log.Fatal("bad CHAIN_ID", zap.Error(err))
	}
	if err := mockModeStartupError(mockTee, chainID); err != nil {
		log.Fatal("refusing to start", zap.Error(err))
	}
	registry := env("TAPP_REGISTRY", "")
	rpcURL := env("RPC_URL", "")

	store, err := acctbroker.OpenSQLite(dbPath)
	if err != nil {
		log.Fatal("open store", zap.Error(err))
	}
	if err := store.Migrate(); err != nil {
		log.Fatal("migrate store", zap.Error(err))
	}

	var resolver appauth.Resolver
	if mockTee {
		resolver, err = appauth.NewStaticResolver(env("APP_SIGNERS", ""))
		if err != nil {
			log.Fatal("bad APP_SIGNERS", zap.Error(err))
		}
	} else {
		resolver = acctbroker.NewTeeResolver(chainID, registry)
	}

	var owners acctbroker.OwnerReader
	if rpcURL != "" && registry != "" {
		owners, err = acctbroker.NewChainOwnerReader(rpcURL, registry)
		if err != nil {
			log.Fatal("chain owner reader", zap.Error(err))
		}
	} else if !mockTee {
		log.Fatal("RPC_URL and TAPP_REGISTRY are required in production")
	}

	fakePath := env("ACCOUNT_FAKE_FILE", "")
	if fakePath == "" {
		log.Fatal("ACCOUNT_FAKE_FILE is required this round")
	}
	accounts, err := accountfake.Load(fakePath)
	if err != nil {
		log.Fatal("load account fake", zap.Error(err))
	}

	alerter := alert.NewWebhook(env("ALERT_WEBHOOK_URL", ""), appID, nil, dedupWindow(), log)
	loopAlerter = alerter
	if env("ALERT_WEBHOOK_URL", "") != "" {
		log.Info("alert webhook configured", zap.Duration("dedup", dedupWindow()))
	} else {
		log.Info("alert webhook not configured — alerts go to logs only")
	}

	broker := acctbroker.NewBroker(
		store, appID, chainID, registry,
		resolver, owners,
		&acctbroker.HTTPInfoClient{Pinned: !mockTee},
		accounts,
		time.Now,
	)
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
	if err := broker.RebuildTrust(ctx); err != nil {
		log.Fatal("rebuild trust set", zap.Error(err))
	}

	var passWG passTracker
	go refreshLoop(ctx, broker, log, &passWG)
	go runAccountPass(ctx, log, time.Minute, "feed", func(c context.Context) error { return broker.PollFeed(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "reaper", func(c context.Context) error { return broker.ReapPlacingOrders(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "outbox", func(c context.Context) error { return broker.DrainOutbox(c, 1000) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "deletes", func(c context.Context) error { return broker.ProcessProviderDeletes(c) }, &passWG)
	go runAccountPass(ctx, log, time.Minute, "triples", func(c context.Context) error { return broker.RefreshOpenOrderTriples(c) }, &passWG)
	stopWarn := startMockWarnLoop(ctx, log, mockTee, time.Minute)
	defer stopWarn()

	srv := &http.Server{Addr: ":" + port, Handler: broker.Handler()}
	log.Info("acctbroker listening",
		zap.String("port", port), zap.String("app_id", appID),
		zap.String("signer", signerAddress.Hex()))
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	select {
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			log.Fatal("listen", zap.Error(err))
		}
	case <-ctx.Done():
		log.Info("shutting down on signal")
		stopWarn()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Warn("graceful shutdown failed", zap.Error(err))
		}
		cancel()
		<-serveErr
		passWG.close(10 * time.Second)
	}
	if err := store.Close(); err != nil {
		log.Warn("store close", zap.Error(err))
	}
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

func refreshLoop(ctx context.Context, b *acctbroker.Broker, log *zap.Logger, wg *passTracker) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !wg.begin() {
				return
			}
			recoverPass(log, "listings", func() {
				if err := b.RefreshListings(ctx); err != nil {
					log.Warn("listing refresh failed", zap.Error(err))
				}
			})
			wg.end()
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
		return errors.New("mock TEE mode is not allowed on mainnet (CHAIN_ID 16661)")
	}
	return nil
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
