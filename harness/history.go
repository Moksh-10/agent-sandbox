package harness

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

// replayed is the conversation rebuilt from the session log.
type replayed struct {
	Messages   []llm.Message
	Pending    []types.ToolCall // requested by the model, no result recorded yet
	Iterations int              // model replies so far
	Calls      int              // tool calls issued so far (call-id counter)
	Resolved   int              // tool calls with a recorded result
	HasUser    bool
}

// replay turns the event log back into model context. This is what makes the
// harness disposable: wake(sessionId) -> getEvents -> replay -> continue.
//
// Only conversation events matter; operational ones (wake, sandbox, turn,
// failure) are skipped. If the previous harness died between a model reply and
// its tool results, the unanswered calls come back as Pending so the new
// harness can finish them instead of confusing the model with a gap.
func replay(events []types.SessionEvent, maxResultBytes int) (replayed, error) {
	var rep replayed
	open := map[string]types.ToolCall{}
	var openOrder []string

	for _, ev := range events {
		switch ev.Type {
		case types.EventUserMessage:
			var p struct{ Text string }
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return rep, fmt.Errorf("event %d (%s): %w", ev.Seq, ev.Type, err)
			}
			rep.Messages = append(rep.Messages, llm.Message{Role: llm.RoleUser, Content: p.Text})
			rep.HasUser = true

		case types.EventAssistantMessage:
			var p types.AssistantMessage
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return rep, fmt.Errorf("event %d (%s): %w", ev.Seq, ev.Type, err)
			}
			msg := llm.Message{Role: llm.RoleAssistant, Content: p.Content}
			for _, c := range p.ToolCalls {
				msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{Name: string(c.Name), Arguments: llm.AnyArgs(c.Arguments)})
				open[c.ID] = c
				openOrder = append(openOrder, c.ID)
				rep.Calls++
			}
			rep.Messages = append(rep.Messages, msg)
			rep.Iterations++

		case types.EventToolResult:
			var res types.ToolResult
			if err := json.Unmarshal(ev.Payload, &res); err != nil {
				return rep, fmt.Errorf("event %d (%s): %w", ev.Seq, ev.Type, err)
			}
			if _, ok := open[res.CallID]; !ok {
				continue // result for a call we never saw; ignore rather than corrupt context
			}
			delete(open, res.CallID)
			rep.Resolved++
			rep.Messages = append(rep.Messages, toolMessage(res, maxResultBytes))
		}
	}

	for _, id := range openOrder {
		if c, ok := open[id]; ok {
			rep.Pending = append(rep.Pending, c)
		}
	}
	return rep, nil
}

func toolMessage(res types.ToolResult, maxBytes int) llm.Message {
	return llm.Message{Role: llm.RoleTool, ToolName: string(res.Name), Content: resultText(res, maxBytes)}
}

// resultText is what the model sees for a tool result.
func resultText(res types.ToolResult, maxBytes int) string {
	var b strings.Builder
	b.WriteString(res.Output)
	if res.Error != "" {
		if b.Len() > 0 && !strings.HasSuffix(res.Output, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("error: " + res.Error)
	}
	if b.Len() == 0 {
		return "(no output)"
	}
	return tools.Truncate(b.String(), maxBytes)
}
