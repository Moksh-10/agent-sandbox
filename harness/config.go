package harness

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

const (
	ModeMock   = "mock"   // scripted plan, no model
	ModeOllama = "ollama" // real agent loop driven by an Ollama model
)

func ValidMode(m string) bool { return m == ModeMock || m == ModeOllama }

// Config is read once at startup and validated up front, so a typo in an env
// var fails the process immediately instead of mid-run.
type Config struct {
	Mode string // default mode for wake; a request may override it

	OllamaHost  string
	Model       string
	Temperature float64
	NumCtx      int

	MaxConcurrentSessions int // sessions running at once before wake answers 429

	MaxIterations   int           // model calls per session before a forced wrap-up
	MaxToolsPerTurn int           // tool calls honored from one model reply
	MaxResultBytes  int           // tool output shown to the model
	ContextBudget   int           // estimated tokens of history allowed before old tool output is stubbed
	LLMTimeout      time.Duration // one model call
	WakeTimeout     time.Duration // one whole wake
	DrainTimeout    time.Duration // how long shutdown waits for running sessions

	// ToolAllowlist, when set, limits the agent to these tools. ReadOnly drops
	// every tool that changes the workspace.
	ToolAllowlist []types.ToolName
	ReadOnly      bool
}

func ConfigFromEnv() (Config, error) {
	c := Config{
		Mode:       envStr("AGENT_MODE", ModeMock),
		OllamaHost: envStr("OLLAMA_HOST", "http://127.0.0.1:11434"),
		Model:      envStr("OLLAMA_MODEL", "qwen3"),
		ReadOnly:   envBool("AGENT_READONLY"),
	}
	var err error
	read := func(name string, def int) int {
		v, e := envInt(name, def)
		if e != nil && err == nil {
			err = e
		}
		return v
	}
	c.NumCtx = read("OLLAMA_NUM_CTX", 8192)
	c.MaxConcurrentSessions = read("AGENT_MAX_CONCURRENT_SESSIONS", 4)
	c.MaxIterations = read("AGENT_MAX_ITERATIONS", 25)
	c.MaxToolsPerTurn = read("AGENT_MAX_TOOLS_PER_TURN", 8)
	c.MaxResultBytes = read("AGENT_MAX_RESULT_BYTES", 12<<10)
	c.ContextBudget = read("AGENT_CONTEXT_BUDGET_TOKENS", 0)
	c.LLMTimeout = time.Duration(read("AGENT_LLM_TIMEOUT_SECONDS", 300)) * time.Second
	c.WakeTimeout = time.Duration(read("AGENT_WAKE_TIMEOUT_SECONDS", 1800)) * time.Second
	c.DrainTimeout = time.Duration(read("AGENT_DRAIN_SECONDS", 30)) * time.Second
	if err != nil {
		return Config{}, err
	}
	if v := os.Getenv("OLLAMA_TEMPERATURE"); v != "" {
		f, e := strconv.ParseFloat(v, 64)
		if e != nil {
			return Config{}, fmt.Errorf("OLLAMA_TEMPERATURE=%q: not a number", v)
		}
		c.Temperature = f
	}
	for _, name := range strings.Split(os.Getenv("AGENT_TOOLS"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			c.ToolAllowlist = append(c.ToolAllowlist, types.ToolName(name))
		}
	}
	c.applyDefaults()
	return c, c.validate()
}

// applyDefaults fills values derived from others.
func (c *Config) applyDefaults() {
	if c.ContextBudget == 0 && c.NumCtx > 0 {
		// Leave headroom for the reply and the tool definitions. Ollama silently
		// drops the oldest context (including the system prompt) when a prompt
		// overflows num_ctx, so we shrink on our side first and visibly.
		c.ContextBudget = c.NumCtx * 7 / 10
	}
}

func (c Config) validate() error {
	if !ValidMode(c.Mode) {
		return fmt.Errorf("AGENT_MODE=%q: want %q or %q", c.Mode, ModeMock, ModeOllama)
	}
	if c.MaxIterations < 1 || c.MaxToolsPerTurn < 1 || c.MaxResultBytes < 256 {
		return fmt.Errorf("agent limits must be positive (iterations=%d tools/turn=%d result bytes=%d)",
			c.MaxIterations, c.MaxToolsPerTurn, c.MaxResultBytes)
	}
	if c.MaxConcurrentSessions < 1 {
		return fmt.Errorf("AGENT_MAX_CONCURRENT_SESSIONS must be at least 1, got %d", c.MaxConcurrentSessions)
	}
	if c.ContextBudget < 512 {
		return fmt.Errorf("context budget of %d tokens is too small (OLLAMA_NUM_CTX=%d)", c.ContextBudget, c.NumCtx)
	}
	if c.LLMTimeout <= 0 || c.WakeTimeout <= 0 || c.DrainTimeout < 0 {
		return fmt.Errorf("timeouts must be positive")
	}
	if c.Model == "" || c.OllamaHost == "" {
		return fmt.Errorf("OLLAMA_HOST and OLLAMA_MODEL must not be empty")
	}
	for _, name := range c.ToolAllowlist {
		if _, ok := tools.Lookup(name); !ok {
			return fmt.Errorf("AGENT_TOOLS names unknown tool %q; known tools: %s", name, strings.Join(tools.Names(), ", "))
		}
	}
	return nil
}

func envStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envBool(k string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func envInt(k string, def int) (int, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: not an integer", k, v)
	}
	return n, nil
}

// defaultConfig is used by tests and anything that builds a Runner by hand.
func defaultConfig() Config {
	c := Config{
		Mode: ModeMock, OllamaHost: "http://127.0.0.1:11434", Model: "qwen3", NumCtx: 8192, MaxConcurrentSessions: 4,
		MaxIterations: 25, MaxToolsPerTurn: 8, MaxResultBytes: 12 << 10,
		LLMTimeout: 5 * time.Minute, WakeTimeout: 30 * time.Minute, DrainTimeout: 5 * time.Second,
	}
	c.applyDefaults()
	return c
}
