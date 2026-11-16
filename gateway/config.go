package gateway

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Moksh-10/agent-sandbox/retry"
)

// Config holds credentials and limits. A tool is only offered to the model when
// its key is set, so a missing key degrades the agent instead of breaking it.
type Config struct {
	ExaKey       string
	ExaBase      string
	Context7Key  string
	Context7Base string

	MaxConcurrent int           // simultaneous outbound calls per service
	Timeout       time.Duration // one attempt
	MaxBytes      int           // tool output returned to the harness
	MaxBody       int64         // upstream response size limit

	// Injectable for tests.
	HTTP   *http.Client
	Policy retry.Policy
}

func ConfigFromEnv() (Config, error) {
	c := Config{
		ExaKey:        strings.TrimSpace(os.Getenv("EXA_API_KEY")),
		ExaBase:       envOr("EXA_BASE_URL", "https://api.exa.ai"),
		Context7Key:   strings.TrimSpace(os.Getenv("CONTEXT7_API_KEY")),
		Context7Base:  envOr("CONTEXT7_BASE_URL", "https://context7.com"),
		MaxConcurrent: 4,
		Timeout:       30 * time.Second,
		MaxBytes:      16 << 10,
		MaxBody:       2 << 20,
		Policy:        retry.Standard,
	}
	if v := os.Getenv("GATEWAY_MAX_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return Config{}, fmt.Errorf("GATEWAY_MAX_CONCURRENCY=%q: want a positive integer", v)
		}
		c.MaxConcurrent = n
	}
	return c, c.Validate()
}

// Validate catches the mistakes that otherwise surface as confusing 401s:
// keys pasted with whitespace, and malformed base URLs.
func (c Config) Validate() error {
	for name, key := range map[string]string{"EXA_API_KEY": c.ExaKey, "CONTEXT7_API_KEY": c.Context7Key} {
		if strings.ContainsAny(key, " \t\r\n\"'") {
			return fmt.Errorf("%s contains whitespace or quotes; paste the bare key", name)
		}
	}
	for name, base := range map[string]string{"EXA_BASE_URL": c.ExaBase, "CONTEXT7_BASE_URL": c.Context7Base} {
		u, err := url.Parse(base)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("%s=%q: want an http(s) URL", name, base)
		}
	}
	return nil
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}
