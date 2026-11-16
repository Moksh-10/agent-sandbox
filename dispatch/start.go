package dispatch

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Moksh-10/agent-sandbox/config"
	"github.com/Moksh-10/agent-sandbox/platform"
)

func Start() {
	config.LoadDotEnvFromWD()
	log := platform.NewLogger("dispatch")

	token := os.Getenv("SB_AGENT_TOKEN")
	addr := env("DISPATCH_ADDR", ":8080")
	opts, err := platform.OptionsFromEnv("dispatch", token, log)
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(2)
	}

	reg := NewRegistry(45 * time.Second)
	dispatcher := NewDispatcher()
	hands := NewHands(dispatcher, 2*time.Minute)

	var picker SandboxPicker = &PickFromRegistry{Reg: reg}
	if env("SANDBOX_ALLOCATOR", "pool") == "orchestrator" {
		factory := NewFactoryClient(env("ORCHESTRATOR_URL", "http://127.0.0.1:7070"), token)
		picker = &PickFromFactory{Factory: factory, Reg: reg, Log: log}
		log.Info("sandbox allocator", "mode", "orchestrator")
	} else {
		log.Info("sandbox allocator", "mode", "registry")
	}

	api := &API{
		Registry: reg, Dispatcher: dispatcher, Hands: hands, Picker: picker,
		Ports: NewPortBook(), Forks: NewForkBook(), Log: log,
	}
	mux := http.NewServeMux()
	api.Mount(mux)

	srv := platform.NewServer(addr, platform.Wrap(opts, mux))
	go func() {
		log.Info("dispatch listening", "addr", addr)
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
	log.Info("dispatch stopped")
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
