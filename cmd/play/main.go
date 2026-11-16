// play creates a session, wakes the harness, and prints what happens.
//
//	go run ./cmd/play                                  # mock plan
//	go run ./cmd/play -mode ollama "list the Go packages in this repo"
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Moksh-10/agent-sandbox/config"
	"github.com/Moksh-10/agent-sandbox/types"
)

func main() {
	mode := flag.String("mode", "mock", "mock (scripted plan) or ollama (real model)")
	timeout := flag.Duration("timeout", 10*time.Minute, "give up waiting after this long")
	flag.Parse()
	message := strings.TrimSpace(strings.Join(flag.Args(), " "))
	if message == "" {
		message = "play"
		if *mode == "ollama" {
			message = "List the top-level directories in the workspace and say what each one is for."
		}
	}

	config.LoadDotEnvFromWD()
	token := getenv("SB_AGENT_TOKEN", "dev-token")
	sessionURL := getenv("SESSION_SERVICE_URL", "http://127.0.0.1:8081")
	harnessURL := getenv("HARNESS_URL", "http://127.0.0.1:8082")

	for name, url := range map[string]string{"session service": sessionURL, "harness": harnessURL} {
		if err := ping(url+"/health", token); err != nil {
			fmt.Fprintf(os.Stderr, "%s not reachable at %s: %v\n", name, url, err)
			fmt.Fprintln(os.Stderr, "start: session-service, dispatch, harness, sandbox-worker")
			os.Exit(1)
		}
	}

	sid := postSession(sessionURL, token, message)
	fmt.Println("session:", sid)
	fmt.Println("task:   ", message)
	if err := postWake(harnessURL, token, sid, *mode); err != nil {
		fmt.Fprintln(os.Stderr, "wake:", err)
		os.Exit(1)
	}

	deadline := time.Now().Add(*timeout)
	after := 0
	failures := 0
	for time.Now().Before(deadline) {
		events, evErr := getEvents(sessionURL, token, sid, after)
		s, sessErr := getSession(sessionURL, token, sid)
		// A failed fetch is not "no news": say so, and give up if it persists
		// rather than waiting out the timeout on a dead service.
		if err := firstErr(evErr, sessErr); err != nil {
			failures++
			fmt.Fprintf(os.Stderr, "poll error (%d/5): %v\n", failures, err)
			if failures >= 5 {
				fmt.Fprintln(os.Stderr, "the session service stopped answering; the session may still be running")
				os.Exit(1)
			}
			time.Sleep(time.Second)
			continue
		}
		failures = 0
		for _, ev := range events {
			after = ev.Seq
			if *mode == "ollama" {
				printEvent(ev)
			}
		}
		if *mode == "mock" {
			fmt.Printf("status=%s sandbox=%s tools=%d/%d\n", s.Status, s.SandboxID, s.Completed, s.TotalTools)
		}
		switch s.Status {
		case types.SessionCompleted:
			fmt.Printf("\ncompleted (%d tool calls)\n", s.Completed)
			if s.FinalMessage != "" {
				fmt.Println("\n" + s.FinalMessage)
			}
			return
		case types.SessionFailed:
			fmt.Fprintln(os.Stderr, "\nfailed:", s.ErrorMessage)
			os.Exit(1)
		}
		time.Sleep(time.Second)
	}
	fmt.Fprintln(os.Stderr, "timed out waiting for the session")
	os.Exit(1)
}

func printEvent(ev types.SessionEvent) {
	switch ev.Type {
	case types.EventAssistantMessage:
		var m types.AssistantMessage
		_ = json.Unmarshal(ev.Payload, &m)
		if t := strings.TrimSpace(m.Content); t != "" && len(m.ToolCalls) > 0 {
			fmt.Println("assistant:", oneLine(t, 200))
		}
		for _, c := range m.ToolCalls {
			fmt.Printf("  -> %s(%s)\n", c.Name, formatArgs(c.Arguments))
		}
	case types.EventToolResult:
		var r types.ToolResult
		_ = json.Unmarshal(ev.Payload, &r)
		text := r.Output
		status := "ok"
		if r.Error != "" {
			status, text = "error", r.Error
		}
		fmt.Printf("  <- %s [%s] %s\n", r.Name, status, oneLine(text, 120))
	case types.EventSandboxProvision:
		var s types.SandboxSlot
		_ = json.Unmarshal(ev.Payload, &s)
		fmt.Println("sandbox:", s.SandboxID)
	case types.EventSandboxLost:
		fmt.Println("sandbox lost:", string(ev.Payload))
	}
}

func formatArgs(args map[string]string) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+oneLine(args[k], 60))
	}
	return strings.Join(parts, ", ")
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func do(method, url, token string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultClient.Do(req)
}

func ping(url, token string) error {
	resp, err := do(http.MethodGet, url, token, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func postSession(base, token, msg string) string {
	body, _ := json.Marshal(map[string]string{"message": msg})
	resp, err := do(http.MethodPost, base+"/v1/sessions", token, body)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var s struct{ ID string }
	_ = json.NewDecoder(resp.Body).Decode(&s)
	return s.ID
}

func postWake(base, token, id, mode string) error {
	resp, err := do(http.MethodPost, base+"/v1/sessions/"+id+"/wake?mode="+mode, token, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func getEvents(base, token, id string, after int) ([]types.SessionEvent, error) {
	var out struct {
		Events []types.SessionEvent `json:"events"`
	}
	err := getJSON(fmt.Sprintf("%s/v1/sessions/%s/events?after=%d", base, id, after), token, &out)
	return out.Events, err
}

func getSession(base, token, id string) (types.Session, error) {
	var out types.Session
	err := getJSON(base+"/v1/sessions/"+id, token, &out)
	return out, err
}

func getJSON(url, token string, out any) error {
	resp, err := do(http.MethodGet, url, token, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}
