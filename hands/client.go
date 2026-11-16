package hands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/types"
)

// Client calls dispatch: execute(worker, call) -> result (outbound poll on the
// worker side).
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func (c *Client) Ping(ctx context.Context) error {
	return platform.Ping(ctx, nil, c.BaseURL)
}

func (c *Client) Execute(ctx context.Context, workerID string, call types.ToolCall) (types.ToolResult, error) {
	var out struct {
		Result types.ToolResult `json:"result"`
	}
	err := c.post(ctx, "/v1/hands/execute", map[string]any{"worker_id": workerID, "call": call}, "execute", &out, 3*time.Minute)
	return out.Result, err
}

func (c *Client) Allocate(ctx context.Context, sessionID string) (types.SandboxSlot, error) {
	var slot types.SandboxSlot
	err := c.post(ctx, "/internal/sandboxes/allocate", map[string]string{"session_id": sessionID}, "allocate sandbox", &slot, 30*time.Second)
	return slot, err
}

// Release is best effort: a sandbox that cannot be released will time out on its own.
func (c *Client) Release(ctx context.Context, slot types.SandboxSlot) {
	_ = c.post(ctx, "/internal/sandboxes/release", slot, "release sandbox", nil, 10*time.Second)
}

func (c *Client) post(ctx context.Context, path string, in any, what string, out any, timeout time.Duration) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	platform.SetRequestID(ctx, req)

	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return platform.ResponseError(resp, what)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
