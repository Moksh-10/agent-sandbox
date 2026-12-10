package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Moksh-10/agent-sandbox/retry"
)

// Ollama talks to a local or remote Ollama server via /api/chat.
// Tool calling needs a model with tool support (e.g. qwen3, llama3.1).
type Ollama struct {
	Host        string // e.g. http://127.0.0.1:11434
	Model       string
	Temperature float64
	NumCtx      int   // context window in tokens; 0 = server default
	NumPredict  int   // generation limit in tokens; 0 = server default
	Think       *bool // nil uses the model default
	MaxRetries  int   // extra attempts for connection errors and 5xx
	HTTP        *http.Client
	Backoff     time.Duration // first retry delay, doubled each time
}

func NewOllama(host, model string) *Ollama {
	return &Ollama{
		Host:       strings.TrimRight(host, "/"),
		Model:      model,
		MaxRetries: 2,
		Backoff:    500 * time.Millisecond,
		// Local models can take minutes to load and answer; the caller's
		// context is the real deadline.
		HTTP: &http.Client{},
	}
}

// ContextWindow reports the configured context length. Zero leaves it to Ollama.
func (o *Ollama) ContextWindow() int { return o.NumCtx }

// ---- wire format ------------------------------------------------------

type wireRequest struct {
	Model    string         `json:"model"`
	Messages []wireMessage  `json:"messages"`
	Tools    []wireTool     `json:"tools,omitempty"`
	Stream   bool           `json:"stream"`
	Think    *bool          `json:"think,omitempty"`
	Options  map[string]any `json:"options,omitempty"`
}

type wireMessage struct {
	Role      string         `json:"role"`
	Content   string         `json:"content"`
	ToolCalls []wireToolCall `json:"tool_calls,omitempty"`
	ToolName  string         `json:"tool_name,omitempty"`
}

type wireToolCall struct {
	Function struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type wireResponse struct {
	Message               wireMessage `json:"message"`
	DoneReason            string      `json:"done_reason"`
	PromptEvalCount       int         `json:"prompt_eval_count"`
	PromptEvalCachedCount int         `json:"prompt_eval_cached_count"`
	EvalCount             int         `json:"eval_count"`
	Error                 string      `json:"error"`
}

// ---- Provider ---------------------------------------------------------

func (o *Ollama) Chat(ctx context.Context, req Request) (Response, error) {
	body, err := json.Marshal(o.toWire(req))
	if err != nil {
		return Response{}, err
	}

	policy := retry.Policy{
		MaxAttempts: o.MaxRetries + 1,
		Base:        o.Backoff,
		Max:         30 * time.Second,
		Jitter:      0.5,
	}
	var resp Response
	err = retry.Do(ctx, policy, func(int) error {
		r, err := o.once(ctx, body)
		resp = r
		return err
	})
	return resp, err
}

// once performs a single HTTP exchange. Errors are classified for retry.Do:
// connection problems and 5xx/429 are worth another try, everything else is not.
func (o *Ollama) once(ctx context.Context, body []byte) (Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.Host+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return Response{}, retry.Permanent(err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := o.client().Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, retry.Permanent(ctx.Err())
		}
		return Response{}, retry.Retryable(fmt.Errorf("ollama not reachable at %s (is `ollama serve` running?): %w", o.Host, err), 0)
	}
	defer httpResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 32<<20))
	if err != nil {
		return Response{}, retry.Retryable(fmt.Errorf("reading ollama response: %w", err), 0)
	}

	if httpResp.StatusCode != http.StatusOK {
		msg := serverMessage(raw)
		switch {
		case httpResp.StatusCode == http.StatusNotFound && strings.Contains(strings.ToLower(msg), "model"):
			return Response{}, retry.Permanent(fmt.Errorf("ollama model %q not found (try `ollama pull %s`): %s", o.Model, o.Model, msg))
		case httpResp.StatusCode == http.StatusBadRequest && strings.Contains(strings.ToLower(msg), "tools"):
			return Response{}, retry.Permanent(fmt.Errorf("model %q does not support tool calling: %s", o.Model, msg))
		case httpResp.StatusCode >= 500 || httpResp.StatusCode == http.StatusTooManyRequests:
			return Response{}, retry.Retryable(fmt.Errorf("ollama HTTP %d: %s", httpResp.StatusCode, msg), retryAfter(httpResp))
		default:
			return Response{}, retry.Permanent(fmt.Errorf("ollama HTTP %d: %s", httpResp.StatusCode, msg))
		}
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep integer arguments exact (no 1e+06)
	var wr wireResponse
	if err := dec.Decode(&wr); err != nil {
		return Response{}, retry.Permanent(fmt.Errorf("decoding ollama response: %w", err))
	}
	if wr.Error != "" {
		return Response{}, retry.Permanent(fmt.Errorf("ollama: %s", wr.Error))
	}
	return fromWire(wr), nil
}

// Ping checks that the server answers and the configured model is installed,
// so a bad setup is reported before the first session instead of during it.
func (o *Ollama) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.Host+"/api/tags", nil)
	if err != nil {
		return err
	}
	resp, err := o.client().Do(req)
	if err != nil {
		return fmt.Errorf("ollama not reachable at %s (is `ollama serve` running?): %w", o.Host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ollama HTTP %d from /api/tags", resp.StatusCode)
	}
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&tags); err != nil {
		return fmt.Errorf("decoding /api/tags: %w", err)
	}
	for _, m := range tags.Models {
		// "qwen3" matches the installed "qwen3:latest".
		if m.Name == o.Model || strings.HasPrefix(m.Name, o.Model+":") {
			return nil
		}
	}
	return fmt.Errorf("ollama model %q is not installed (try `ollama pull %s`)", o.Model, o.Model)
}

func (o *Ollama) client() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return http.DefaultClient
}

func retryAfter(resp *http.Response) time.Duration {
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}

func serverMessage(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return e.Error
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

func (o *Ollama) toWire(req Request) wireRequest {
	wr := wireRequest{Model: o.Model, Think: o.Think}
	if req.DisableThinking && o.Think != nil && *o.Think {
		think := false
		wr.Think = &think
	}
	opts := map[string]any{"temperature": o.Temperature}
	if o.NumCtx > 0 {
		opts["num_ctx"] = o.NumCtx
	}
	if o.NumPredict > 0 {
		opts["num_predict"] = o.NumPredict
	}
	wr.Options = opts

	for _, m := range req.Messages {
		wm := wireMessage{Role: string(m.Role), Content: m.Content, ToolName: m.ToolName}
		for _, tc := range m.ToolCalls {
			var c wireToolCall
			c.Function.Name = tc.Name
			c.Function.Arguments = tc.Arguments
			if c.Function.Arguments == nil {
				c.Function.Arguments = map[string]any{}
			}
			wm.ToolCalls = append(wm.ToolCalls, c)
		}
		wr.Messages = append(wr.Messages, wm)
	}
	for _, t := range req.Tools {
		var wt wireTool
		wt.Type = "function"
		wt.Function.Name = t.Name
		wt.Function.Description = t.Description
		wt.Function.Parameters = t.Parameters
		wr.Tools = append(wr.Tools, wt)
	}
	return wr
}

func fromWire(wr wireResponse) Response {
	msg := Message{Role: RoleAssistant, Content: wr.Message.Content}
	for _, tc := range wr.Message.ToolCalls {
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	return Response{
		Message: msg,
		Usage: Usage{
			PromptTokens: wr.PromptEvalCount, CompletionTokens: wr.EvalCount,
			CacheReadTokens: wr.PromptEvalCachedCount,
		},
		StopReason: wr.DoneReason,
	}
}

var _ Provider = (*Ollama)(nil)

// ErrEmptyResponse is returned by callers that require some output.
var ErrEmptyResponse = errors.New("model returned neither text nor tool calls")
