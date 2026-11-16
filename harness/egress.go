package harness

import (
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/Moksh-10/agent-sandbox/egress"
	"github.com/Moksh-10/agent-sandbox/secrets"
)

// startEgressIfConfigured runs the host-side secret-substitution proxy when
// EGRESS_ADDR is set. Real keys stay here; the worker only ever sees dummies
// written to SANDBOX_DUMMY_SECRETS_FILE.
func startEgressIfConfigured(log *slog.Logger) {
	addr := os.Getenv("EGRESS_ADDR")
	if addr == "" {
		return
	}
	bindingsSpec := os.Getenv("EGRESS_SECRET_BINDINGS")
	allowSpec := os.Getenv("EGRESS_ALLOW") // host:splice|substitute,host2:deny

	hostToEnv := map[string]string{}
	for _, part := range strings.Split(bindingsSpec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		host, envName, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		hostToEnv[strings.TrimSpace(host)] = strings.TrimSpace(envName)
	}

	var names []string
	for _, n := range hostToEnv {
		names = append(names, n)
	}
	bundlePath := env("SANDBOX_DUMMY_SECRETS_FILE", ".agent/dummy-secrets.env")
	bundle, err := secrets.MintBundle(names)
	if err != nil {
		log.Warn("egress: no secret bindings; proxy will splice/deny only", "error", err)
		bundle = secrets.Bundle{}
	} else if err := os.MkdirAll(".agent", 0o750); err != nil {
		log.Warn("egress: could not create .agent", "error", err)
	} else if err := bundle.WriteFile(bundlePath); err != nil {
		log.Warn("egress: could not write dummy bundle", "error", err)
	} else {
		log.Info("wrote sandbox dummy secrets", "path", bundlePath, "n", len(bundle))
	}

	var bindings []secrets.Binding
	for host, envName := range hostToEnv {
		real := os.Getenv(envName)
		dummy := bundle[envName]
		if real == "" || dummy == "" {
			continue
		}
		bindings = append(bindings, secrets.Binding{Dummy: dummy, Real: real, Host: host})
	}

	allow := map[string]egress.Verdict{}
	for _, part := range strings.Split(allowSpec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		host, verdict, ok := strings.Cut(part, ":")
		if !ok {
			allow[strings.ToLower(part)] = egress.Splice
			continue
		}
		switch strings.ToLower(strings.TrimSpace(verdict)) {
		case "substitute", "sub":
			allow[strings.ToLower(strings.TrimSpace(host))] = egress.Substitute
		case "deny":
			allow[strings.ToLower(strings.TrimSpace(host))] = egress.Deny
		default:
			allow[strings.ToLower(strings.TrimSpace(host))] = egress.Splice
		}
	}
	for host := range hostToEnv {
		if _, ok := allow[strings.ToLower(host)]; !ok {
			allow[strings.ToLower(host)] = egress.Substitute
		}
	}

	p := &egress.Proxy{
		Policy: &egress.Policy{
			Allow: allow,
			Sub:   secrets.NewSubstitutor(bindings),
		},
		Log: log,
	}
	go func() {
		log.Info("egress proxy starting", "addr", addr, "bindings", len(bindings), "allow", len(allow))
		if err := http.ListenAndServe(addr, p); err != nil {
			log.Error("egress proxy stopped", "error", err)
		}
	}()
}
