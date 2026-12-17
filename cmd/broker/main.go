package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/broker"
	"github.com/0gfoundation/0g-sandbox/internal/chain"
	"github.com/0gfoundation/0g-sandbox/internal/config"
	"github.com/0gfoundation/0g-sandbox/internal/indexer"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/0gfoundation/0g-sandbox/web"
)

func main() {
	log, _ := zap.NewProduction()
	defer log.Sync() //nolint:errcheck

	cfg, err := config.LoadBroker()
	if err != nil {
		log.Fatal("config load failed", zap.Error(err))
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
	appKey, err := tee.Get(ctx)
	if err != nil {
		log.Fatal("failed to retrieve TEE signing key", zap.Error(err))
	}
	cfg.Chain.TEEPrivateKey = appKey.PrivateKeyHex

	// ── Chain client ──────────────────────────────────────────────────────────
	onchain, err := chain.NewClient(cfg)
	if err != nil {
		log.Fatal("chain client init failed", zap.Error(err))
	}

	// ── Payment layer ─────────────────────────────────────────────────────────
	var payment broker.PaymentLayer
	if cfg.Broker.PaymentLayerURL != "" {
		payment = broker.NewHTTPPaymentLayer(cfg.Broker.PaymentLayerURL, onchain.PrivateKey(), log, rdb, cfg.Broker.DepositPollIntervalSec, cfg.Broker.DepositPollTimeoutSec, cfg.Broker.MonitorIntervalSec)
		log.Info("payment layer configured", zap.String("url", cfg.Broker.PaymentLayerURL))
	} else {
		payment = broker.NewNoopPaymentLayer(log)
		log.Info("payment layer: noop (PAYMENT_LAYER_URL not set)")
	}

	// ── Provider indexer ──────────────────────────────────────────────────────
	idx := indexer.New(onchain, rdb, log)
	idx.LoadFromRedis(ctx)
	go idx.Run(ctx)

	// ── Balance monitor ───────────────────────────────────────────────────────
	mon := broker.NewMonitor(
		rdb, onchain, payment, log,
		cfg.Broker.MonitorIntervalSec,
		cfg.Broker.TopupIntervals,
		cfg.Broker.ThresholdIntervals,
	)
	go mon.Run(ctx)

	// ── HTTP server ───────────────────────────────────────────────────────────
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	r.GET("/api/info", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"contract_address": cfg.Chain.ContractAddress,
			"tapp_registry":    cfg.Chain.TappRegistry,
			"app_id":           os.Getenv("BACKEND_APP_NAME"),
			"chain_id":         cfg.Chain.ChainID,
			"rpc_url":          cfg.Chain.RPCURL,
		})
	})

	r.GET("/", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", web.UserHTML)
	})
	r.GET("/static/ethers.js", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", web.EthersJS)
	})
	r.GET("/static/logo.svg", func(c *gin.Context) {
		c.Data(http.StatusOK, "image/svg+xml", web.LogoSVG)
	})

	r.GET("/api/providers", func(c *gin.Context) {
		providers := idx.GetAll()
		if providers == nil {
			providers = []indexer.ProviderRecord{}
		}
		c.JSON(http.StatusOK, providers)
	})

	if os.Getenv("BROKER_DEBUG") == "true" {
		registerMonitor(r, rdb, cfg.Chain.AdminList(), mon.GetSessions, log)
	}

	// Provider reverse proxy — eliminates CORS: browser calls /proxy/:addr/* (same origin)
	// and broker forwards server-side to the actual provider URL.
	r.Any("/proxy/:providerAddr/*path", func(c *gin.Context) {
		// Single hop only: a provider URL pointing back at this relay would
		// otherwise recurse in-process until exhaustion.
		if c.GetHeader(broker.RelayLoopHeader) != "" {
			c.JSON(http.StatusLoopDetected, gin.H{"error": "relay loop"})
			return
		}
		providerAddr := strings.ToLower(c.Param("providerAddr"))
		rec, ok := idx.Get(providerAddr)
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "provider not found"})
			return
		}
		// The URL is verbatim on-chain data any registered app owner controls;
		// this is an unauthenticated public endpoint. Scheme/host validation
		// here, destination-IP validation at dial time (post-DNS) in the
		// guarded transport — cloud metadata, loopback, and the broker's own
		// network are unreachable through the relay.
		target, err := url.Parse(rec.URL)
		if err != nil || broker.ValidateRelayTarget(target) != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "invalid provider URL"})
			return
		}
		proxy := broker.GuardedRelayProxy(target)
		c.Request.URL.Path = c.Param("path")
		proxy.ServeHTTP(c.Writer, c.Request)
	})

	// Session endpoints — called by the billing proxy (TEE-signed requests).
	sessionHandler := broker.NewSessionHandler(idx, onchain, payment, rdb, log, cfg.Broker.TopupIntervals, cfg.Broker.DepositPollTimeoutSec)
	r.POST("/api/session", sessionHandler.HandlePost)
	r.DELETE("/api/session/:id", sessionHandler.HandleDelete)

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	srv := &http.Server{
		Addr:    addr,
		Handler: r,
	}

	go func() {
		log.Info("broker started", zap.String("addr", srv.Addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("broker listen failed", zap.Error(err))
		}
	}()

	// ── Graceful shutdown ─────────────────────────────────────────────────────
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Info("broker shutting down")
	cancel()
}

// registerMonitor mounts GET /api/monitor, the live session registry. It
// names every active sandbox with its owner wallet, provider and pricing, so
// it is never public: the caller must sign as one of admins, and with no
// admin configured the route stays off even under BROKER_DEBUG — a debug flag
// left on in a deployment must not publish the fleet.
//
// The signature must bind this request (action "GET:/api/monitor" and
// body_sha256). The broker checks no provider binding, so a legacy, unbound
// message an admin signed for any provider would otherwise pass here too, and
// that provider could replay it to read the registry until it expires.
func registerMonitor(r *gin.Engine, rdb *redis.Client, admins []string, sessions func(context.Context) []broker.SessionEntry, log *zap.Logger) {
	if len(admins) == 0 {
		log.Warn("BROKER_DEBUG is set but ADMIN_ADDRESSES is empty; GET /api/monitor stays disabled")
		return
	}
	bound := auth.MiddlewareWithOptions(rdb, auth.Options{RequireRequestBinding: true})
	r.GET("/api/monitor", bound, requireAdmin(admins), func(c *gin.Context) {
		list := sessions(c.Request.Context())
		if list == nil {
			list = []broker.SessionEntry{}
		}
		c.JSON(http.StatusOK, gin.H{
			"total_sessions": len(list),
			"sessions":       list,
		})
	})
	log.Info("debug route enabled: GET /api/monitor (admin-signed)", zap.Strings("admins", admins))
}

// requireAdmin admits only wallets in admins (lowercased hex, as
// ChainConfig.AdminList returns them). Runs after auth.Middleware.
func requireAdmin(admins []string) gin.HandlerFunc {
	return func(c *gin.Context) {
		wallet := strings.ToLower(c.GetString("wallet_address"))
		for _, a := range admins {
			if a == wallet {
				c.Next()
				return
			}
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin only"})
	}
}
