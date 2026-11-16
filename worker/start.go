package worker

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Moksh-10/agent-sandbox/config"
	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/secrets"
	"github.com/Moksh-10/agent-sandbox/types"
)

func Start() {
	config.LoadDotEnvFromWD()
	log := platform.NewLogger("worker")

	concurrency, _ := strconv.Atoi(env("SANDBOX_WORKER_CONCURRENCY", "4"))
	workspace, _ := filepath.Abs(env("SANDBOX_WORKSPACE", "."))
	dummies := loadDummySecrets(log)

	p := &Poller{
		ControlURL: env("DISPATCH_URL", env("CONTROL_PLANE_URL", "http://127.0.0.1:8080")),
		Token:      os.Getenv("SB_AGENT_TOKEN"),
		Workspace:  workspace,
		DummyEnv:   dummies,
		Meta: types.SandboxWorker{
			ID:           env("SANDBOX_WORKER_ID", "sandbox-local-1"),
			Capabilities: Capabilities(),
			Workspace:    workspace,
		},
		Concurrency: concurrency,
		Log:         log,
	}
	SetDummySecrets(dummies)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Info("sandbox worker polling", "control", p.ControlURL, "worker_id", p.Meta.ID, "workspace", workspace, "dummy_secrets", len(dummies))
	p.Run(ctx)
	log.Info("sandbox worker stopped")
}

func loadDummySecrets(log *slog.Logger) map[string]string {
	path := env("SANDBOX_DUMMY_SECRETS_FILE", ".agent/dummy-secrets.env")
	if b, err := secrets.LoadBundle(path); err == nil && len(b) > 0 {
		log.Info("loaded dummy secrets bundle", "path", path, "n", len(b))
		return b
	}
	if raw := os.Getenv("SANDBOX_DUMMY_SECRETS"); raw != "" {
		out := map[string]string{}
		for _, part := range strings.Split(raw, ",") {
			name, val, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok || !secrets.IsDummy(val) {
				continue
			}
			out[name] = val
		}
		return out
	}
	return nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
