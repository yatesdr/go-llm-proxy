package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go-llm-proxy/internal/auth"
	"go-llm-proxy/internal/config"
	"go-llm-proxy/internal/handler"
	"go-llm-proxy/internal/httputil"
	"go-llm-proxy/internal/lb"
	"go-llm-proxy/internal/mailer"
	"go-llm-proxy/internal/mcp"
	"go-llm-proxy/internal/metrics"
	"go-llm-proxy/internal/pipeline"
	"go-llm-proxy/internal/ratelimit"
	"go-llm-proxy/internal/usage"
)

// Version is set at build time via -ldflags:
//
//	go build -ldflags "-X main.Version=v0.3.8" .
//
// When unset (dev builds), defaults to "dev".
var Version = "dev"

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	addUser := flag.Bool("adduser", false, "interactively add a new API key to the config")
	serveConfigPage := flag.Bool("serve-config-generator", false, "serve the config generator UI at GET /")
	serveDashboard := flag.Bool("serve-dashboard", false, "serve the usage dashboard at /usage")
	logMetrics := flag.Bool("log-metrics", false, "enable per-request usage logging to SQLite")
	usageReport := flag.Bool("usage-report", false, "print usage summary report and exit")
	modelReport := flag.Bool("model-report", false, "print per-model usage report and exit")
	reportDays := flag.Int("report-days", 30, "number of days to include in reports")
	usageDBPath := flag.String("usage-db", "", "path to SQLite usage database (overrides config)")
	logDebug := flag.Bool("log-debug", false, "enable debug-level logging for translation troubleshooting")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("go-llm-proxy", Version)
		return
	}

	if *addUser {
		auth.RunAddUser(*configPath)
		return
	}

	// Handle report modes: load config to find DB path, then print report and exit.
	if *usageReport || *modelReport {
		dbPath := *usageDBPath
		if dbPath == "" {
			cs, err := config.NewConfigStore(*configPath)
			if err == nil {
				if cfg := cs.Get(); cfg.UsageDB != "" {
					dbPath = cfg.UsageDB
				}
			}
		}
		if dbPath == "" {
			dbPath = "usage.db"
		}
		if *usageReport {
			usage.RunUsageReport(dbPath, *reportDays)
		}
		if *modelReport {
			usage.RunModelReport(dbPath, *reportDays)
		}
		return
	}

	logLevel := slog.LevelInfo
	if *logDebug {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: logLevel,
	})))

	cs, err := config.NewConfigStore(*configPath)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	cfg := cs.Get()

	// Initialize usage logger if enabled via CLI flag or config.
	var ul *usage.UsageLogger
	if *logMetrics || cfg.LogMetrics {
		dbPath := *usageDBPath
		if dbPath == "" && cfg.UsageDB != "" {
			dbPath = cfg.UsageDB
		}
		if dbPath == "" {
			dbPath = "usage.db"
		}
		var err error
		ul, err = usage.NewUsageLogger(dbPath)
		if err != nil {
			slog.Error("failed to open usage database", "error", err, "path", dbPath)
			os.Exit(1)
		}
		slog.Info("usage logging enabled", "db", dbPath)
	}

	// Point connect:// backends at the Eidonix connect hub (defaults apply when
	// the config has no connect block). Re-applied on every reload below.
	httputil.SetConnect(cfg.ConnectSettings())
	httputil.SetConnectKey(cfg.ConnectKey())

	// Auto-detect context window sizes from backends (async, non-blocking).
	config.DetectContextWindows(cs)

	// Start health checker for model availability tracking. The probe
	// interval (health_interval, default 30s) is read once at startup.
	healthStore := config.NewHealthStore(cs, cfg.EffectiveHealthInterval(), 5*time.Second)
	// Let the usage-logging funnel update backend health from real request
	// outcomes (esp. external backends, which are otherwise probed only once).
	handler.SetHealthStore(healthStore)
	// Feed periodic probe results into the load balancer's health gate so
	// probed-down replicas are skipped by selection.
	healthStore.SetBackendListener(lb.SetProbeHealth)

	// Create the processing pipeline (shared by all handlers).
	pl := pipeline.NewPipeline(cs, httputil.NewHTTPClient())

	proxy := handler.NewProxyHandler(cs, ul, pl)
	responses := handler.NewResponsesHandler(cs, ul, pl)
	messages := handler.NewMessagesHandler(cs, ul, pl)
	models := handler.NewModelsHandler(cs, healthStore)
	rl := ratelimit.NewRateLimiter(cfg.TrustedProxies)
	// Per-key max_concurrent applies to the model request endpoints only,
	// not to listings, token counts, search, audio or documents.
	inflight := ratelimit.NewConcurrency()
	limited := func(h http.Handler) http.Handler { return auth.ConcurrencyMiddleware(inflight, h) }

	dashEnabled := (*serveDashboard || cfg.UsageDashboard) && ul != nil
	// Admin routes always mount; the handler answers 404 until an admin
	// password exists (admin_password, or the dashboard password when the
	// dashboard is enabled), so enabling it is a config reload, not a restart.
	dashRl := ratelimit.NewRateLimiter(cfg.TrustedProxies)
	uiSessions := handler.NewSessionStore()
	lastAdminPW := cfg.EffectiveAdminPassword()
	lastDashPW := cfg.UsageDashboardPassword

	cs.SetOnReload(func(newCfg *config.Config) {
		httputil.SetConnect(newCfg.ConnectSettings())
		httputil.SetConnectKey(newCfg.ConnectKey())
		rl.SetTrustedProxies(newCfg.TrustedProxies)
		healthStore.RefreshFromConfig()
		// Re-probe all backends so a changed key/backend reflects immediately,
		// instead of showing status frozen from the last process start.
		healthStore.RecheckAll()
		if dashRl != nil {
			dashRl.SetTrustedProxies(newCfg.TrustedProxies)
		}
		if newCfg.EffectiveAdminPassword() != lastAdminPW || newCfg.UsageDashboardPassword != lastDashPW {
			lastAdminPW = newCfg.EffectiveAdminPassword()
			lastDashPW = newCfg.UsageDashboardPassword
			uiSessions.RevokeAll()
		}
		config.DetectContextWindows(cs)
	})

	// Watch config file for changes (auto-reload on save).
	stopWatch, err := cs.Watch()
	if err != nil {
		slog.Error("failed to watch config file", "error", err)
		// Non-fatal: SIGHUP still works as a fallback.
	}

	// Reload config on SIGHUP (manual trigger, systemd ExecReload).
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGHUP)
		for range sig {
			slog.Info("received SIGHUP, reloading config")
			if err := cs.Load(); err != nil {
				slog.Error("failed to reload config", "error", err)
			}
		}
	}()

	mux := http.NewServeMux()
	mux.Handle("GET /healthz", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	}))
	metricsCollector := metrics.NewCollector()
	handler.SetMetricsCollector(metricsCollector)
	metricsHandler := handler.NewMetricsHandler(cs, metricsCollector, healthStore, uiSessions)
	mux.Handle("GET /metrics", ratelimit.RateLimitMiddleware(rl, metricsHandler))
	mux.Handle("GET /v1/metrics", ratelimit.RateLimitMiddleware(rl, metricsHandler))
	if *serveConfigPage || cfg.ServeConfigGenerator {
		configPage := handler.NewConfigPageHandler(cs, healthStore)
		mux.Handle("GET /{$}", configPage)
		slog.Info("config generator page enabled at GET /")
	}
	if dashEnabled {
		dash := handler.NewUsageDashboardHandler(cs, ul, dashRl)
		dash.SetSessions(uiSessions)
		mux.Handle("GET /usage", http.HandlerFunc(dash.LoginPage))
		mux.Handle("POST /usage", http.HandlerFunc(dash.HandleLogin))
		mux.Handle("POST /usage/logout", http.HandlerFunc(dash.HandleLogout))
		mux.Handle("GET /usage/data", http.HandlerFunc(dash.ServeData))
		slog.Info("usage dashboard enabled at /usage")
	}
	// Self-service enrollment (public join pages). Always mounted; a join
	// link answers "not active" until enrollment is configured.
	mailSender := &mailer.SMTP{}
	handler.NewEnrollHandler(cs, rl, mailSender).Mount(mux)
	{
		admin := handler.NewAdminHandler(cs, dashRl, healthStore, ul)
		admin.SetSessions(uiSessions)
		admin.Mailer = mailSender
		mux.Handle("GET /admin", http.HandlerFunc(admin.Root))
		mux.Handle("GET /admin/", http.HandlerFunc(admin.Root))
		mux.Handle("GET /admin/login", http.HandlerFunc(admin.LoginPage))
		mux.Handle("POST /admin/login", http.HandlerFunc(admin.HandleLogin))
		mux.Handle("POST /admin/logout", http.HandlerFunc(admin.HandleLogout))
		mux.Handle("GET /admin/users", admin.RequirePage(admin.UsersPage))
		mux.Handle("GET /admin/users/data", admin.RequireAPI(admin.UsersData))
		mux.Handle("POST /admin/users/mutate", admin.RequireAPI(admin.UsersMutate))
		mux.Handle("GET /admin/models", admin.RequirePage(admin.ModelsPage))
		mux.Handle("GET /admin/chat", admin.RequirePage(admin.ModelsPage))
		mux.Handle("GET /admin/models/data", admin.RequireAPI(admin.ModelsData))
		mux.Handle("POST /admin/models/mutate", admin.RequireAPI(admin.ModelsMutate))
		mux.Handle("GET /admin/connect/data", admin.RequireAPI(admin.ConnectData))
		mux.Handle("POST /admin/backends/probe", admin.RequireAPI(admin.BackendsProbe))
		mux.Handle("GET /admin/audio", admin.RequirePage(admin.AudioPage))
		mux.Handle("GET /admin/audio/data", admin.RequireAPI(admin.AudioData))
		mux.Handle("POST /admin/audio/mutate", admin.RequireAPI(admin.AudioMutate))
		mux.Handle("GET /admin/documents", admin.RequirePage(admin.DocumentsPage))
		mux.Handle("GET /admin/documents/data", admin.RequireAPI(admin.DocumentsData))
		mux.Handle("POST /admin/documents/mutate", admin.RequireAPI(admin.DocumentsMutate))
		mux.Handle("POST /admin/workloads/probe", admin.RequireAPI(admin.WorkloadProbe))
		mux.Handle("GET /admin/enrollment", admin.RequirePage(admin.EnrollmentPage))
		mux.Handle("GET /admin/enrollment/data", admin.RequireAPI(admin.EnrollmentData))
		mux.Handle("POST /admin/enrollment/mutate", admin.RequireAPI(admin.EnrollmentMutate))
		// Legacy processors API remains as a compatibility surface for the
		// Chat helpers card; it is no longer an administrator-facing tab.
		mux.Handle("GET /admin/processors", admin.RequirePage(admin.ProcessorsPage))
		mux.Handle("GET /admin/processors/data", admin.RequireAPI(admin.ProcessorsData))
		mux.Handle("POST /admin/processors/mutate", admin.RequireAPI(admin.ProcessorsMutate))
		if cfg.EffectiveAdminPassword() != "" {
			slog.Info("admin page enabled at /admin")
		}
	}
	mux.Handle("GET /v1/models", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, models)))
	mux.Handle("GET /v1/models/status", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, http.HandlerFunc(models.ServeStatus))))
	mux.Handle("POST /v1/responses", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, limited(responses))))
	mux.Handle("POST /v1/responses/compact", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs,
		limited(http.HandlerFunc(responses.HandleCompact)),
	)))
	countTokens := handler.NewCountTokensHandler(cs, ul)
	mux.Handle("POST /v1/messages/count_tokens", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, countTokens)))
	mux.Handle("POST /anthropic/v1/messages/count_tokens", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, countTokens)))
	mux.Handle("POST /v1/messages", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, limited(messages))))
	mux.Handle("POST /anthropic/v1/messages", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, limited(messages))))
	audio := handler.NewAudioHandler(cs, proxy)
	documents := handler.NewDocumentHandler(cs)
	mux.Handle("POST /v1/audio/transcriptions", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, audio)))
	mux.Handle("POST /v1/audio/translations", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, audio)))
	mux.Handle("POST /v1/audio/speech", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, audio)))
	mux.Handle("GET /v1/audio/voices", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, audio)))
	for _, route := range []string{"/layout-parsing", "/restructure-pages", "/v1/layout-parsing", "/v1/restructure-pages"} {
		mux.Handle("POST "+route, ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, documents)))
	}
	mux.Handle("POST /v1/search", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, handler.NewSearchHandler(pl))))
	mux.Handle("GET /v1/capabilities", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, handler.NewCapabilitiesHandler(cs, pl))))
	mux.Handle("/v1/", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, limited(proxy))))
	mux.Handle("/anthropic/", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, limited(proxy))))

	// MCP endpoint for web search (OpenCode, Qwen Code, any MCP client).
	mcpHandler := mcp.NewHandler(cs, pl)
	mux.Handle("GET /mcp/sse", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, http.HandlerFunc(mcpHandler.ServeSSE))))
	mux.Handle("POST /mcp/messages", ratelimit.RateLimitMiddleware(rl, auth.AuthMiddleware(cs, http.HandlerFunc(mcpHandler.ServeMessages))))
	if cfg.Processors.WebSearchKey != "" {
		slog.Info("MCP endpoint enabled at /mcp/sse (web_search tool available)")
	}

	// Qdrant vector database proxy with app isolation.
	if cfg.Services.Qdrant != nil {
		qdrant := handler.NewQdrantHandler(cs, ul)
		mux.Handle("/qdrant/", ratelimit.RateLimitMiddleware(rl, auth.AppKeyAuthMiddleware(cs, qdrant)))
		slog.Info("qdrant proxy enabled at /qdrant/", "backend", cfg.Services.Qdrant.Backend, "app_keys", len(cfg.Services.Qdrant.AppKeys))
	}

	// Start health checker background goroutine.
	healthStore.Start(context.Background())

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           httputil.RecoveryMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 16, // 64 KB
		// Note: no WriteTimeout — streaming SSE responses can run for minutes.
	}

	// Graceful shutdown on SIGTERM/SIGINT.
	go func() {
		quit := make(chan os.Signal, 1)
		signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
		sig := <-quit
		slog.Info("shutting down", "signal", sig.String())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			slog.Error("shutdown error", "error", err)
		}
		rl.Close()
		if dashRl != nil {
			dashRl.Close()
		}
		if ul != nil {
			if err := ul.Close(); err != nil {
				slog.Error("closing usage database", "error", err)
			}
		}
		healthStore.Stop()

		if stopWatch != nil {
			stopWatch()
		}
	}()

	slog.Info("starting server", "listen", cfg.Listen)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		slog.Error("server failed", "error", err)
		os.Exit(1)
	}
	slog.Info("server stopped")
}
