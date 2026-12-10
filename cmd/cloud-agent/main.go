// cloud-agent serves durable coding sessions and launches Docker sandboxes.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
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
	flag.Parse()

	model, key := os.Getenv("ANTHROPIC_MODEL"), os.Getenv("ANTHROPIC_API_KEY")
	if model == "" || key == "" {
		return errors.New("ANTHROPIC_MODEL and ANTHROPIC_API_KEY must be set")
	}
	agent, err := cloudagent.NewServer(*data, os.Getenv("SB_AGENT_TOKEN"), llm.NewAnthropic(model, key), cloudagent.Docker{Image: *image})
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
	log.Printf("cloud agent listening on %s", *addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
