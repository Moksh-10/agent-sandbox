package main

import (
	"testing"

	"github.com/Moksh-10/agent-sandbox/llm"
)

func TestOllamaProviderUsesLocalDefaultsWithoutClaudeCredentials(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OLLAMA_HOST", "")
	t.Setenv("OLLAMA_MODEL", "")
	t.Setenv("OLLAMA_NUM_CTX", "")
	t.Setenv("OLLAMA_THINK", "")
	t.Setenv("OLLAMA_NUM_PREDICT", "")

	provider, err := modelProvider("ollama")
	if err != nil {
		t.Fatal(err)
	}
	model, ok := provider.(*llm.Ollama)
	if !ok {
		t.Fatalf("provider = %T, want *llm.Ollama", provider)
	}
	if model.Host != "http://127.0.0.1:11434" || model.Model != "qwen3:4b" || model.NumCtx != 32768 || model.NumPredict != 4096 || model.Think != nil {
		t.Fatalf("unexpected Ollama defaults: %s, %s, %d", model.Host, model.Model, model.NumCtx)
	}

	t.Setenv("OLLAMA_HOST", "localhost:8080")
	t.Setenv("OLLAMA_MODEL", "test:1b")
	t.Setenv("OLLAMA_NUM_CTX", "8192")
	t.Setenv("OLLAMA_NUM_PREDICT", "2048")
	t.Setenv("OLLAMA_THINK", "false")
	provider, err = modelProvider("ollama")
	if err != nil {
		t.Fatal(err)
	}
	model = provider.(*llm.Ollama)
	if model.Host != "http://localhost:8080" || model.Model != "test:1b" || model.NumCtx != 8192 || model.NumPredict != 2048 || model.Think == nil || *model.Think {
		t.Fatalf("unexpected Ollama configuration: %s, %s, %d", model.Host, model.Model, model.NumCtx)
	}
}
