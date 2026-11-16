package harness

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/tools"
)

// keepRecent is how many of the latest messages compaction never touches: the
// model is usually still working with them.
const keepRecent = 6

// minStubBytes: results smaller than this are not worth replacing.
const minStubBytes = 300

const stubPrefix = "[output omitted to save context"

// estimateTokens is a deliberately rough size estimate (about 4 bytes per
// token). It only has to be good enough to act before the model server starts
// silently dropping the front of the prompt.
func estimateTokens(msgs []llm.Message, defs []llm.ToolDef) int {
	bytes := 0
	for _, m := range msgs {
		bytes += len(m.Content) + 16
		for _, c := range m.ToolCalls {
			args, _ := json.Marshal(c.Arguments)
			bytes += len(c.Name) + len(args)
		}
	}
	for _, d := range defs {
		params, _ := json.Marshal(d.Parameters)
		bytes += len(d.Name) + len(d.Description) + len(params)
	}
	return bytes / 4
}

// compact keeps the conversation under budget by replacing the content of old
// tool results with a short stub, oldest first, until it fits. Messages are
// never removed or reordered, so every tool call keeps its result and the
// provider's pairing rules stay satisfied. The full output remains in the
// session log; the model can re-run the tool if it still needs it.
//
// If that is not enough (the recent results alone are too big), a second pass
// shortens the oversized recent ones to their head and tail instead of dropping
// them, since the model is still using them.
//
// It returns how many results were changed. msgs is modified in place.
func compact(msgs []llm.Message, defs []llm.ToolDef, budget int) int {
	if estimateTokens(msgs, defs) <= budget {
		return 0
	}
	changed := 0
	protectedFrom := max(0, len(msgs)-keepRecent)

	for i := 0; i < protectedFrom; i++ {
		m := &msgs[i]
		if m.Role != llm.RoleTool || len(m.Content) < minStubBytes || isStub(m.Content) {
			continue
		}
		m.Content = fmt.Sprintf("%s (%d bytes); re-run %s if you still need it]", stubPrefix, len(m.Content), m.ToolName)
		changed++
		if estimateTokens(msgs, defs) <= budget {
			return changed
		}
	}

	for i := protectedFrom; i < len(msgs); i++ {
		m := &msgs[i]
		if m.Role != llm.RoleTool || len(m.Content) <= recentCap || isTruncated(m.Content) {
			continue
		}
		m.Content = tools.Truncate(m.Content, recentCap)
		changed++
		if estimateTokens(msgs, defs) <= budget {
			break
		}
	}
	return changed
}

// recentCap is how much of a recent tool result survives the second pass.
const recentCap = 2000

func isStub(s string) bool {
	return len(s) >= len(stubPrefix) && s[:len(stubPrefix)] == stubPrefix
}

func isTruncated(s string) bool { return strings.Contains(s, "bytes truncated] ...") }
