package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/retry"
	"github.com/Moksh-10/agent-sandbox/types"
)

type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Retry bounds the retries for transient failures. Zero means a sensible
	// default. Every call is safe to repeat: reads and PUTs are idempotent by
	// nature, and event appends carry an idempotency key.
	Retry retry.Policy
}

var defaultRetry = retry.Policy{MaxAttempts: 4, Base: 200 * time.Millisecond, Max: 3 * time.Second, Jitter: 0.5}

func (c *Client) Ping(ctx context.Context) error {
	return platform.Ping(ctx, c.HTTP, c.BaseURL)
}

func (c *Client) Get(ctx context.Context, id string) (types.Session, error) {
	var sess types.Session
	err := c.call(ctx, http.MethodGet, "/v1/sessions/"+id, nil, "get session", &sess)
	return sess, err
}

const eventsPageSize = 500

// GetEvents returns every event with seq > after, paging through the log so a
// resuming harness always sees the complete history.
func (c *Client) GetEvents(ctx context.Context, id string, after int) ([]types.SessionEvent, error) {
	var all []types.SessionEvent
	for {
		var out struct {
			Events []types.SessionEvent `json:"events"`
		}
		path := fmt.Sprintf("/v1/sessions/%s/events?after=%d&limit=%d", id, after, eventsPageSize)
		if err := c.call(ctx, http.MethodGet, path, nil, "get events", &out); err != nil {
			return nil, err
		}
		all = append(all, out.Events...)
		if len(out.Events) < eventsPageSize {
			return all, nil
		}
		after = out.Events[len(out.Events)-1].Seq
	}
}

// Emit appends an event. The key is chosen once here and reused by every retry
// of this call, so a request that timed out after the server stored it cannot
// produce a duplicate event.
func (c *Client) Emit(ctx context.Context, id, eventType string, payload any) error {
	key := platform.NewRequestID() + platform.NewRequestID()
	return c.call(ctx, http.MethodPost, "/v1/sessions/"+id+"/events",
		map[string]any{"type": eventType, "payload": payload, "key": key}, "emit event", nil)
}

func (c *Client) PutMeta(ctx context.Context, id string, meta types.Session) error {
	return c.call(ctx, http.MethodPut, "/v1/sessions/"+id+"/meta", meta, "put meta", nil)
}

// call performs one JSON request, retrying transient failures (network errors,
// 429, 502, 503, 504) with backoff. A non-2xx response becomes an error that
// carries the server's own message; 4xx other than 429 is never retried.
func (c *Client) call(ctx context.Context, method, path string, in any, what string, out any) error {
	var payload []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		payload = b
	}
	policy := c.Retry
	if policy.MaxAttempts == 0 {
		policy = defaultRetry
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	return retry.Do(ctx, policy, func(int) error {
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return retry.Permanent(err)
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		platform.SetRequestID(ctx, req)

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return retry.Permanent(ctx.Err())
			}
			return retry.Retryable(fmt.Errorf("%s: %w", what, err), 0)
		}
		defer resp.Body.Close()
		switch {
		case resp.StatusCode < 300:
			if out == nil {
				return nil
			}
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				return retry.Permanent(fmt.Errorf("%s: decoding response: %w", what, err))
			}
			return nil
		case platform.Transient(resp.StatusCode):
			return retry.Retryable(platform.ResponseError(resp, what), platform.RetryAfter(resp))
		default:
			return retry.Permanent(platform.ResponseError(resp, what))
		}
	})
}
