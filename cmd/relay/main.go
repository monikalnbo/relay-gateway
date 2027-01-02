package main

// 唯一组装入口：读配置 -> 初始化基础设施 -> 注入 application/worker -> 起 HTTP 服务 -> 优雅关闭。
// 禁止在此编写业务规则、定时循环或重试逻辑（后台任务统一归 internal/application/worker）。

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/admin"
	"github.com/monikalnbo/relay-gateway/internal/application/gateway"
	"github.com/monikalnbo/relay-gateway/internal/application/recharge"
	"github.com/monikalnbo/relay-gateway/internal/application/settlement"
	"github.com/monikalnbo/relay-gateway/internal/application/worker"
	"github.com/monikalnbo/relay-gateway/internal/domain/customer"
	"github.com/monikalnbo/relay-gateway/internal/domain/money"
	"github.com/monikalnbo/relay-gateway/internal/domain/protocol"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/config"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/crypto"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/logging"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/postgres"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/queue"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/redis"
	"github.com/monikalnbo/relay-gateway/internal/infrastructure/upstream"
	"github.com/monikalnbo/relay-gateway/internal/interfaces/console"
	"github.com/monikalnbo/relay-gateway/internal/interfaces/httpapi"
	"github.com/monikalnbo/relay-gateway/internal/observability"
	"github.com/monikalnbo/relay-gateway/internal/shared"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to YAML config")
	scriptsDir := flag.String("scripts", "scripts/redis", "path to Redis Lua scripts directory")
	flag.Parse()

	logger := logging.NewStdout()
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		logger.Error("main", "", "failed to load config", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	if cfg.Logging.File != "" {
		if fl, err := logging.NewFile(cfg.Logging.File, cfg.Logging.RotateMaxMB); err == nil {
			logger = fl
			defer fl.Close()
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 1. Master Key 自动解锁（0400 文件 / secret）
	keyring, err := crypto.LoadKeyringFromFile(cfg.MasterKey.File)
	if err != nil {
		logger.Error("main", "", "failed to unlock master key", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	hasher := crypto.NewBcryptHasher()
	signer := crypto.NewSessionSigner(keyring.DeriveSessionSecret())
	idGen := crypto.NewIDGenerator()

	// 2. 基础设施：PostgreSQL / Redis / 待结算持久化队列 / 上游客户端
	pgStore, err := postgres.New(ctx, cfg.PostgresDSN, cfg.Postgres.MaxOpenConns, cfg.Postgres.MaxIdleConns)
	if err != nil {
		logger.Error("main", "", "failed to connect postgres", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	defer pgStore.Close()

	rdb, err := redis.New(ctx, cfg.RedisAddr, cfg.RedisPassword, cfg.Redis.DB, cfg.Redis.SettledTTLSeconds, *scriptsDir)
	if err != nil {
		logger.Error("main", "", "failed to connect redis", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	defer rdb.Close()

	pendingQueue, err := queue.NewFileQueue(cfg.Queue.Dir)
	if err != nil {
		logger.Error("main", "", "failed to open pending settlement queue", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
	defer pendingQueue.Close()

	upClient := upstream.New(
		keyring,
		logger,
		cfg.Upstream.ConnectTimeout(),
		cfg.Upstream.StreamIdleTimeout(),
		cfg.Upstream.AllowInsecureLocal,
	)

	// 3. 首次启动按需初始化管理员账号（若不存在且已注入密码）
	if cfg.AdminBootstrapPass != "" {
		if _, err := pgStore.GetByName(ctx, cfg.Admin.BootstrapName); errors.Is(err, shared.ErrNotFound) {
			pwHash, hErr := hasher.Hash(cfg.AdminBootstrapPass)
			if hErr != nil {
				logger.Error("main", "", "failed to hash bootstrap admin password", map[string]any{"error": hErr.Error()})
				os.Exit(1)
			}
			admCust, cErr := pgStore.Create(ctx, customer.Customer{
				Name:         cfg.Admin.BootstrapName,
				PasswordHash: pwHash,
				Role:         customer.RoleAdmin,
				Status:       customer.StatusActive,
				TokenVersion: 1,
			}, money.MicroYuan(cfg.Billing.SignupGiftMicro))
			if cErr == nil {
				_ = rdb.SetBalance(ctx, admCust.ID, admCust.Balance)
				_ = rdb.SetCustomerVersion(ctx, admCust.ID, admCust.TokenVersion)
				logger.Info("main", "", "bootstrapped admin account", map[string]any{"name": admCust.Name, "id": admCust.ID})
			}
		}
	}

	// 4. 组装用例与后台 worker
	metrics := observability.NewMetrics()
	settler := &settlement.Settler{
		Ledger:     pgStore,
		Customers:  pgStore,
		Admission:  rdb,
		Queue:      pendingQueue,
		Metrics:    metrics,
		Logger:     logger,
		MaxPending: cfg.Queue.MaxPending,
	}
	recharger := &recharge.Recharger{
		Ledger:    pgStore,
		Customers: pgStore,
		Admission: rdb,
		Audit:     pgStore.Audit(),
		Options:   pgStore.Options(),
	}
	admSvc := &admin.Admin{
		Customers:   pgStore,
		Tokens:      pgStore.Tokens(),
		Groups:      pgStore.Groups(),
		Channels:    pgStore.Channels(),
		Audit:       pgStore.Audit(),
		Options:     pgStore.Options(),
		Redemptions: pgStore.Redemptions(),
		Admission:   rdb,
		Upstream:    upClient,
		Cipher:      keyring,
		Hasher:      hasher,
		GiftMicro:   money.MicroYuan(cfg.Billing.SignupGiftMicro),
	}
	gw := &gateway.Gateway{
		Customers:           pgStore,
		Tokens:              pgStore.Tokens(),
		Groups:              pgStore.Groups(),
		Channels:            pgStore.Channels(),
		ResponseRoutes:      pgStore.ResponseRoutes(),
		Ledger:              pgStore,
		Admission:           rdb,
		Upstream:            upClient,
		Settler:             settler,
		Converter:           protocol.NewConverter(),
		IDGen:               idGen,
		Metrics:             metrics,
		Logger:              logger,
		TokenCacheTTL:       60 * time.Second,
		DefaultMaxTokens:    cfg.Billing.DefaultMaxTokens,
		DisconnectBytesPTok: cfg.Billing.DisconnectOutputBytesPerToken,
		CircuitThreshold:    cfg.Upstream.CircuitFailureThreshold,
		CircuitCooldown:     cfg.Upstream.CircuitCooldown(),
	}

	bgWorker := &worker.Worker{
		Interval: time.Duration(cfg.Queue.RetryIntervalSeconds) * time.Second,
		Logger:   logger,
		Tasks: []worker.Task{
			&worker.PendingSettlementTask{
				Queue:      pendingQueue,
				Settler:    settler,
				Admission:  rdb,
				MaxPending: cfg.Queue.MaxPending,
				Metrics:    metrics,
			},
			&worker.PartitionTask{
				Ledger:  pgStore,
				Metrics: metrics,
			},
			&worker.ChannelHealthTask{
				Channels: pgStore.Channels(),
				Upstream: upClient,
				Cooldown: cfg.Upstream.CircuitCooldown(),
			},
		},
	}
	// A3/D1: 启动时先同步完成首轮回放与分区预建，再对外放行 HTTP 请求
	bgWorker.RunOnce(ctx)
	go func() {
		_ = bgWorker.RunLoop(ctx)
	}()

	// 5. 组装 HTTP 服务
	var httpSrv *httpapi.Server
	consoleHandler := &console.Handler{
		Customers:    pgStore,
		Tokens:       pgStore.Tokens(),
		Groups:       pgStore.Groups(),
		Channels:     pgStore.Channels(),
		Ledger:       pgStore,
		Stats:        pgStore.Stats(),
		Audit:        pgStore.Audit(),
		Options:      pgStore.Options(),
		Redemptions:  pgStore.Redemptions(),
		Admission:    rdb,
		Queue:        pendingQueue,
		Admin:        admSvc,
		Recharger:    recharger,
		Hasher:       hasher,
		Signer:       signer,
		Metrics:      metrics,
		SessionTTL:   time.Duration(cfg.Server.SessionTTLHours) * time.Hour,
		CookieSecure: cfg.Server.CookieSecure,
		MaxBodyBytes: cfg.Server.MaxBodyBytes,
		ReqIDFn: func(r *http.Request) requestid.ID {
			return httpapi.RequestIDFromContext(r.Context())
		},
	}
	httpSrv = &httpapi.Server{
		Gateway:        gw,
		Console:        consoleHandler,
		IDGen:          idGen,
		TrustedProxies: cfg.TrustedProxyPrefixes,
		WebDir:         cfg.Server.WebDir,
		MaxBodyBytes:   cfg.Server.MaxBodyBytes,
		Logger:         logger,
		HealthCheck: func(hCtx context.Context) []observability.Health {
			pgErr := pgStore.Ping(hCtx)
			rdErr := rdb.Ping(hCtx)
			paused, _ := rdb.IsGlobalPaused(hCtx)
			return []observability.Health{
				{Module: "postgres", OK: pgErr == nil, Detail: errStr(pgErr)},
				{Module: "redis", OK: rdErr == nil, Detail: errStr(rdErr)},
				{Module: "queue", OK: !paused, Detail: boolDetail(paused, "admission paused due to backlog")},
			}
		},
	}
	consoleHandler.ClientIPFn = httpSrv.ClientIP

	handler, err := httpSrv.Handler()
	if err != nil {
		logger.Error("main", "", "invalid route configuration", map[string]any{"error": err.Error()})
		os.Exit(1)
	}

	server := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = server.Shutdown(shutCtx)
	}()

	logger.Info("main", "", "relay-gateway listening", map[string]any{"addr": cfg.Server.Listen})
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("main", "", "http server stopped with error", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func boolDetail(flag bool, msg string) string {
	if flag {
		return msg
	}
	return ""
}
