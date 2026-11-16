package harness

import (
	"strings"

	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

const basePrompt = `You are a software engineering agent working inside a sandboxed workspace. You can only act through the tools provided.

How to work:
- Look before you change anything: use list_dir and grep to find things, then read_file to understand them.
- All paths are relative to the workspace root.
- Make small, targeted changes with edit_file. Use write_file only for new files or full rewrites.
- After changing code, verify it with shell (build, run tests) when the project allows it.
- If a tool returns an error, read it, correct your call or change approach. Do not repeat a call that already failed or returned the same result.
- Be economical: you have a limited number of steps.`

const finishPrompt = `When the task is done, reply with a short final answer that says what you did and anything the user should know. A reply with no tool calls ends the session.`

// buildSystemPrompt describes only what this session can actually do, so the
// model is never told about a tool it cannot call.
func buildSystemPrompt(offered []tools.Spec) string {
	has := map[types.ToolName]bool{}
	for _, s := range offered {
		has[s.Name] = true
	}

	var b strings.Builder
	b.WriteString(basePrompt)

	var extra []string
	if has[types.ToolWebSearch] {
		extra = append(extra, "- Use web_search for current facts, error messages, or topics outside the workspace. Quote what you rely on and mention the URL.")
	}
	if has[types.ToolResolveLibrary] && has[types.ToolQueryDocs] {
		extra = append(extra, "- For a library's API, call resolve_library_id first, then query_docs with the returned id and one focused question. Prefer this over guessing an API from memory.")
	}
	if !has[types.ToolWrite] && !has[types.ToolEdit] && !has[types.ToolShell] {
		extra = append(extra, "- This session is read-only: you can inspect and research, but you cannot change files or run commands.")
	}
	if len(extra) > 0 {
		b.WriteString("\n" + strings.Join(extra, "\n"))
	}
	b.WriteString("\n\n" + finishPrompt)
	return b.String()
}
