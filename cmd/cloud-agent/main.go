// cloud-agent serves durable coding sessions and launches Docker sandboxes.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Moksh-10/agent-sandbox/cloudagent"
	"github.com/Moksh-10/agent-sandbox/llm"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:8090", "HTTP listen address")
	data := flag.String("data", "cloud-agent-data", "durable session directory")
	image := flag.String("image", "sb-agent-cloud-sandbox:local", "locally built Docker sandbox image")
	provider := flag.String("provider", "anthropic", "model backend: anthropic or ollama")
	flag.Parse()

	model, err := modelProvider(*provider)
	if err != nil {
		return err
	}
	agent, err := cloudagent.NewServer(*data, os.Getenv("SB_AGENT_TOKEN"), model, cloudagent.Docker{Image: *image})
	if err != nil {
		return err
	}
	defer agent.Close()
	server := &http.Server{
		Addr: *addr, Handler: agent.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 4 * time.Minute, IdleTimeout: 30 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
		}
	}()
	log.Printf("cloud agent listening on %s with %s", *addr, *provider)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func modelProvider(provider string) (llm.Provider, error) {
	switch provider {
	case "anthropic":
		model, key := os.Getenv("ANTHROPIC_MODEL"), os.Getenv("ANTHROPIC_API_KEY")
		if model == "" || key == "" {
			return nil, errors.New("ANTHROPIC_MODEL and ANTHROPIC_API_KEY must be set")
		}
		return llm.NewAnthropic(model, key), nil
	case "ollama":
		host := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
		if host == "" {
			host = "127.0.0.1:11434"
		}
		if !strings.Contains(host, "://") {
			host = "http://" + host
		}
		endpoint, err := url.Parse(host)
		if err != nil || endpoint.Hostname() == "" || endpoint.User != nil ||
			endpoint.RawQuery != "" || endpoint.Fragment != "" ||
			(endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return nil, errors.New("OLLAMA_HOST must be an HTTP or HTTPS endpoint without credentials")
		}
		name := strings.TrimSpace(os.Getenv("OLLAMA_MODEL"))
		if name == "" {
			name = "qwen3:4b"
		}
		model := llm.NewOllama(endpoint.String(), name)
		model.HTTP.Timeout = 3 * time.Minute
		model.Temperature = 0.2
		model.NumCtx, err = nonnegativeEnv("OLLAMA_NUM_CTX", 32768)
		if err != nil {
			return nil, err
		}
		model.NumPredict, err = nonnegativeEnv("OLLAMA_NUM_PREDICT", 4096)
		if err != nil {
			return nil, err
		}
		if value := strings.TrimSpace(os.Getenv("OLLAMA_THINK")); value != "" {
			think, err := strconv.ParseBool(value)
			if err != nil {
				return nil, errors.New("OLLAMA_THINK must be true or false")
			}
			model.Think = &think
		}
		return model, nil
	default:
		return nil, fmt.Errorf("unknown model provider %q, choose anthropic or ollama", provider)
	}
}

func nonnegativeEnv(name string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("%s must be a nonnegative integer", name)
	}
	return parsed, nil
}
