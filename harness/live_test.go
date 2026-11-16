package harness

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/types"
)

// Live check against a real Ollama model. Unit tests prove the loop's code is
// right; only this shows a particular model can actually drive it. It is slow
// and depends on the model, so it only runs when you ask for it:
//
//	LIVE_OLLAMA=1 OLLAMA_MODEL=qwen3 go test ./harness -run Live -v -timeout 10m
func TestLiveOllamaCompletesASmallTask(t *testing.T) {
	if os.Getenv("LIVE_OLLAMA") != "1" {
		t.Skip("set LIVE_OLLAMA=1 to run against a real Ollama model")
	}
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	model := llm.NewOllama(cfg.OllamaHost, cfg.Model)
	model.NumCtx = cfg.NumCtx
	if err := model.Ping(context.Background()); err != nil {
		t.Fatalf("model not ready: %v", err)
	}

	e := newEnv(t)
	e.r.Provider = model
	e.r.Config = cfg
	e.r.Config.MaxIterations = 12

	// Replace the task with something checkable.
	ctx := context.Background()
	if err := e.store.Patch(ctx, e.sessID, func(s *types.Session) {
		s.UserMessage = "Read hello.txt, then create a file named reply.txt containing the same text in upper case. Then say you are done."
	}); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	if err := e.r.Wake(runCtx, e.sessID, ModeOllama); err != nil {
		t.Fatalf("wake: %v", err)
	}

	s := e.session(t)
	t.Logf("final answer: %s", s.FinalMessage)
	t.Logf("tool calls: %d", s.Completed)
	data, err := os.ReadFile(filepath.Join(e.hands.workspace, "reply.txt"))
	if err != nil {
		t.Fatalf("the model never created reply.txt: %v", err)
	}
	if !strings.Contains(strings.ToUpper(string(data)), "HELLO WORLD") {
		t.Fatalf("reply.txt = %q", data)
	}
}
