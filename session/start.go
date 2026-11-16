package session

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Moksh-10/agent-sandbox/config"
	"github.com/Moksh-10/agent-sandbox/platform"
)

func Start() {
	config.LoadDotEnvFromWD()
	log := platform.NewLogger("session")
	token := os.Getenv("SB_AGENT_TOKEN")
	addr := env("SESSION_ADDR", ":8081")

	opts, err := platform.OptionsFromEnv("session", token, log)
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(2)
	}

	// SESSION_DATA_DIR makes the log durable across restarts. Without it the
	// store is in memory and a restart loses every session.
	store := NewStore()
	if dir := os.Getenv("SESSION_DATA_DIR"); dir != "" {
		fsync := !strings.EqualFold(os.Getenv("SESSION_FSYNC"), "off")
		if store, err = OpenStore(dir, fsync, log); err != nil {
			log.Error("could not open the session store", "dir", dir, "error", err)
			os.Exit(1)
		}
		defer store.Close()
	} else {
		log.Warn("SESSION_DATA_DIR is not set: sessions live in memory and are lost on restart")
	}
	platform.DefaultMetrics.Set("sessions_stored", float64(store.Count()))

	api := &API{Store: store, Log: log}
	mux := http.NewServeMux()
	api.Mount(mux)

	srv := platform.NewServer(addr, platform.Wrap(opts, mux))
	go func() {
		log.Info("session service listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("server stopped", "error", err)
			os.Exit(1)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	<-ctx.Done()
	stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	log.Info("session service stopped")
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
