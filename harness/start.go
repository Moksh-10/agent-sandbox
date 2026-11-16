package harness

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Moksh-10/agent-sandbox/config"
	"github.com/Moksh-10/agent-sandbox/gateway"
	"github.com/Moksh-10/agent-sandbox/hands"
	"github.com/Moksh-10/agent-sandbox/langfuse"
	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/session"
)

func Start() {
	config.LoadDotEnvFromWD()
	log := platform.NewLogger("harness")

	cfg, err := ConfigFromEnv()
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(2)
	}
	gwCfg, err := gateway.ConfigFromEnv()
	if err != nil {
		log.Error("invalid gateway configuration", "error", err)
		os.Exit(2)
	}
	token := os.Getenv("SB_AGENT_TOKEN")
	addr := env("HARNESS_ADDR", ":8082")
	opts, err := platform.OptionsFromEnv("harness", token, log)
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(2)
	}

	model := llm.NewOllama(cfg.OllamaHost, cfg.Model)
	model.Temperature = cfg.Temperature
	model.NumCtx = cfg.NumCtx

	gw := gateway.New(gwCfg, log)
	if enabled := gw.Enabled(); len(enabled) > 0 {
		log.Info("gateway tools enabled", "tools", enabled)
	} else {
		log.Info("no gateway tools enabled (set EXA_API_KEY and/or CONTEXT7_API_KEY to add web search and library docs)")
	}

	lfCfg, err := langfuse.ConfigFromEnv()
	if err != nil {
		log.Error("invalid langfuse configuration", "error", err)
		os.Exit(2)
	}
	lf, err := langfuse.New(lfCfg, log)
	if err != nil {
		log.Error("langfuse init failed", "error", err)
		os.Exit(2)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := lf.Shutdown(flushCtx); err != nil {
			log.Warn("langfuse shutdown", "error", err)
		}
	}()
	if !lf.Enabled() {
		log.Info("langfuse tracing disabled (set LANGFUSE_PUBLIC_KEY and LANGFUSE_SECRET_KEY to enable)")
	}

	runner := &Runner{
		Sessions: &session.Client{
			BaseURL: env("SESSION_SERVICE_URL", "http://127.0.0.1:8081"),
			Token:   token,
		},
		Hands: &hands.Client{
			BaseURL: env("DISPATCH_URL", "http://127.0.0.1:8080"),
			Token:   token,
		},
		Gateway:  gw,
		Provider: model,
		Tracer:   lf,
		Config:   cfg,
		Log:      log,
	}

	runCtx, cancelRuns := context.WithCancel(context.Background())
	defer cancelRuns()
	api := &API{Runner: runner, Log: log, BaseCtx: runCtx}
	mux := http.NewServeMux()
	api.Mount(mux)

	startEgressIfConfigured(log)

	srv := platform.NewServer(addr, platform.Wrap(opts, mux))
	go func() {
		log.Info("harness listening", "addr", addr, "default_mode", cfg.Mode, "model", cfg.Model, "ollama", cfg.OllamaHost)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("server stopped", "error", err)
			os.Exit(1)
		}
	}()

	// Say up front if the model is unreachable or not installed.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := model.Ping(ctx); err != nil {
			log.Warn("model check failed (mock mode still works)", "error", err)
		} else {
			log.Info("model ready", "model", cfg.Model)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	<-ctx.Done()
	stop()

	// Drain: refuse new wakes, let running sessions finish, then interrupt
	// the stragglers. An interrupted session is recorded as failed and can be
	// resumed with another wake, so nothing is lost.
	api.BeginDrain()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	if !api.Wait(cfg.DrainTimeout) {
		log.Warn("sessions still running after the grace period; interrupting them", "grace", cfg.DrainTimeout)
		cancelRuns()
		api.Wait(5 * time.Second)
	}
	log.Info("harness stopped")
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
