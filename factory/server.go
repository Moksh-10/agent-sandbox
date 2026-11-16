package factory

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/Moksh-10/agent-sandbox/platform"
)

func Start() {
	log := platform.NewLogger("factory")
	token := os.Getenv("SB_AGENT_TOKEN")
	addr := getenv("ORCHESTRATOR_ADDR", ":7070")
	workerBase := getenv("ORCHESTRATOR_WORKER_BASE_URL", "http://127.0.0.1:9090")

	mu := sync.Mutex{}
	live := map[string]string{}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteJSON(w, 200, map[string]string{"role": "sandbox-factory", "status": "ok"})
	})
	mux.HandleFunc("POST /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		id := fmt.Sprintf("sb-%d", time.Now().UnixNano())
		mu.Lock()
		live[id] = req.SessionID
		mu.Unlock()
		log.Info("created sandbox slot", "id", id, "session", req.SessionID, "worker_url", workerBase)
		platform.WriteJSON(w, 201, map[string]string{"sandbox_id": id, "base_url": workerBase})
	})
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		delete(live, r.PathValue("id"))
		mu.Unlock()
		w.WriteHeader(204)
	})

	log.Info("sandbox-factory listening", "addr", addr)
	opts, err := platform.OptionsFromEnv("factory", token, log)
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(2)
	}
	if err := platform.NewServer(addr, platform.Wrap(opts, mux)).ListenAndServe(); err != nil {
		log.Error("server stopped", "error", err)
	}
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
