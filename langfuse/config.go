package langfuse

import (
	"fmt"
	"os"
	"strings"
)

// DefaultCloudBase is Langfuse Cloud EU. Override with LANGFUSE_BASE_URL for
// us.cloud.langfuse.com / jp.cloud.langfuse.com / hipaa.cloud.langfuse.com.
const DefaultCloudBase = "https://cloud.langfuse.com"

// Config is read once at harness startup. Tracing is off unless both keys are set.
type Config struct {
	PublicKey string
	SecretKey string
	BaseURL   string // host root, e.g. https://cloud.langfuse.com
}

// Enabled is true when both project keys are present.
func (c Config) Enabled() bool {
	return c.PublicKey != "" && c.SecretKey != ""
}

// ConfigFromEnv reads LANGFUSE_PUBLIC_KEY, LANGFUSE_SECRET_KEY, and optional
// LANGFUSE_BASE_URL. Missing keys means tracing is disabled (not an error).
func ConfigFromEnv() (Config, error) {
	c := Config{
		PublicKey: strings.TrimSpace(os.Getenv("LANGFUSE_PUBLIC_KEY")),
		SecretKey: strings.TrimSpace(os.Getenv("LANGFUSE_SECRET_KEY")),
		BaseURL:   strings.TrimSpace(os.Getenv("LANGFUSE_BASE_URL")),
	}
	if c.BaseURL == "" {
		c.BaseURL = DefaultCloudBase
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if !strings.HasPrefix(c.BaseURL, "https://") && !strings.HasPrefix(c.BaseURL, "http://") {
		return c, fmt.Errorf("LANGFUSE_BASE_URL=%q: want an http(s) URL (e.g. %s)", c.BaseURL, DefaultCloudBase)
	}
	if (c.PublicKey == "") != (c.SecretKey == "") {
		return c, fmt.Errorf("set both LANGFUSE_PUBLIC_KEY and LANGFUSE_SECRET_KEY, or neither")
	}
	return c, nil
}
