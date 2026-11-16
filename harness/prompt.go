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
		extra = append(extra, "- Use web_search for current facts, error messages, or topics outside the workspace. Quote what you rely on and mention the URL. Pass async=true to keep working while it runs.")
	}
	if has[types.ToolResolveLibrary] && has[types.ToolQueryDocs] {
		extra = append(extra, "- For a library's API, call resolve_library_id first, then query_docs with the returned id and one focused question. Prefer this over guessing an API from memory. Pass async=true on query_docs to overlap other work.")
	}
	if has[types.ToolComputer] {
		extra = append(extra, "- computer is computer-use: 1280×720 virtual desktop. Screenshot (or use the post-action screenshot) before clicking. Coordinates are screenshot pixels from the top-left. Use left_click then type; prefer keyboard shortcuts when clicks miss. After a few actions, read what the screenshot description shows before continuing.")
	}
	if has[types.ToolStartAsyncTask] {
		extra = append(extra, "- For longer background work, start_async_task(goal) returns a task_id immediately; check_async_task / list_async_tasks collect results while you stay responsive.")
	}
	if has[types.ToolAwaitTools] {
		extra = append(extra, "- await_tools waits for outstanding async tool jobs you started with async=true. Completed async results are also injected automatically before each step.")
	}
	if !has[types.ToolWrite] && !has[types.ToolEdit] && !has[types.ToolShell] && !has[types.ToolComputer] {
		extra = append(extra, "- This session is read-only: you can inspect and research, but you cannot change files or run commands.")
	}
	if len(extra) > 0 {
		b.WriteString("\n" + strings.Join(extra, "\n"))
	}
	b.WriteString("\n\n" + finishPrompt)
	return b.String()
}
