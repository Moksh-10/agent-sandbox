package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Moksh-10/agent-sandbox/retry"
)

type Anthropic struct {
	Model  string
	APIKey string
	URL    string
	HTTP   *http.Client
}

func NewAnthropic(model, apiKey string) *Anthropic {
	return &Anthropic{
		Model: model, APIKey: apiKey,
		URL:  "https://api.anthropic.com/v1/messages",
		HTTP: &http.Client{Timeout: 2 * time.Minute},
	}
}

type claudeBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text,omitempty"`
	ID      string          `json:"id,omitempty"`
	Name    string          `json:"name,omitempty"`
	Input   *map[string]any `json:"input,omitempty"`
	ToolID  string          `json:"tool_use_id,omitempty"`
	Content string          `json:"content,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

type claudeMessage struct {
	Role Role          `json:"role"`
	Body []claudeBlock `json:"content"`
}

type claudeTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"input_schema"`
}

type claudeRequest struct {
	Model        string            `json:"model"`
	MaxTokens    int               `json:"max_tokens"`
	CacheControl map[string]string `json:"cache_control"`
	System       string            `json:"system,omitempty"`
	Messages     []claudeMessage   `json:"messages"`
	Tools        []claudeTool      `json:"tools,omitempty"`
}

func (a *Anthropic) Chat(ctx context.Context, req Request) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	payload := claudeRequest{
		Model: a.Model, MaxTokens: 4096,
		CacheControl: map[string]string{"type": "ephemeral"},
	}
	for _, tool := range req.Tools {
		payload.Tools = append(payload.Tools, claudeTool{tool.Name, tool.Description, tool.Parameters})
	}
	for _, message := range req.Messages {
		if message.Role == RoleSystem {
			payload.System += message.Content + "\n"
			continue
		}
		role := message.Role
		var blocks []claudeBlock
		switch role {
		case RoleTool:
			role = RoleUser
			blocks = append(blocks, claudeBlock{
				Type: "tool_result", ToolID: message.ToolCallID,
				Content: message.Content, IsError: message.ToolError,
			})
		default:
			if message.Content != "" {
				blocks = append(blocks, claudeBlock{Type: "text", Text: message.Content})
			}
			for _, call := range message.ToolCalls {
				input := call.Arguments
				if input == nil {
					input = map[string]any{}
				}
				blocks = append(blocks, claudeBlock{Type: "tool_use", ID: call.ID, Name: call.Name, Input: &input})
			}
		}
		last := len(payload.Messages) - 1
		if last >= 0 && payload.Messages[last].Role == role {
			payload.Messages[last].Body = append(payload.Messages[last].Body, blocks...)
		} else {
			payload.Messages = append(payload.Messages, claudeMessage{Role: role, Body: blocks})
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, err
	}
	var response Response
	err = retry.Do(ctx, retry.Standard, func(int) error {
		var callErr error
		response, callErr = a.chatOnce(ctx, body)
		return callErr
	})
	return response, err
}

func (a *Anthropic) chatOnce(ctx context.Context, body []byte) (Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL, bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("x-api-key", a.APIKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("content-type", "application/json")
	res, err := a.HTTP.Do(req)
	if err != nil {
		return Response{}, retry.Retryable(err, 0)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		err := fmt.Errorf("Anthropic HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(detail)))
		if res.StatusCode == 429 || res.StatusCode >= 500 {
			err = retry.Retryable(err, retryAfter(res))
		}
		return Response{}, err
	}

	var result struct {
		Content    []claudeBlock `json:"content"`
		StopReason string        `json:"stop_reason"`
		Usage      struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
			Read   int `json:"cache_read_input_tokens"`
			Write  int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	decoder := json.NewDecoder(io.LimitReader(res.Body, 2<<20))
	decoder.UseNumber()
	if err := decoder.Decode(&result); err != nil {
		return Response{}, fmt.Errorf("decode Anthropic response: %w", err)
	}
	message := Message{Role: RoleAssistant}
	for _, block := range result.Content {
		switch block.Type {
		case "text":
			message.Content += block.Text
		case "tool_use":
			if block.ID == "" || block.Name == "" || block.Input == nil {
				return Response{}, fmt.Errorf("Anthropic returned an incomplete tool call")
			}
			message.ToolCalls = append(message.ToolCalls, ToolCall{ID: block.ID, Name: block.Name, Arguments: *block.Input})
		}
	}
	return Response{
		Message: message, StopReason: result.StopReason,
		Usage: Usage{
			PromptTokens:     result.Usage.Input + result.Usage.Read + result.Usage.Write,
			CompletionTokens: result.Usage.Output,
			CacheReadTokens:  result.Usage.Read, CacheWriteTokens: result.Usage.Write,
		},
	}, nil
}
