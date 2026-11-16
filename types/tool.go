package types

import "time"

type ToolName string

const (
	ToolRead    ToolName = "read_file"
	ToolWrite   ToolName = "write_file"
	ToolEdit    ToolName = "edit_file"
	ToolListDir ToolName = "list_dir"
	ToolShell   ToolName = "shell"
	ToolGrep    ToolName = "grep"

	// Gateway tools run on the harness side, where the API keys live, never
	// inside the sandbox.
	ToolWebSearch      ToolName = "web_search"
	ToolResolveLibrary ToolName = "resolve_library_id"
	ToolQueryDocs      ToolName = "query_docs"

	// Computer use: a virtual desktop inside the sandbox (screenshot + input).
	ToolComputer ToolName = "computer"

	// Harness-local control tools for async work (never sent to the sandbox).
	ToolAwaitTools      ToolName = "await_tools"
	ToolListAsyncJobs   ToolName = "list_async_jobs"
	ToolStartAsyncTask  ToolName = "start_async_task"
	ToolCheckAsyncTask  ToolName = "check_async_task"
	ToolListAsyncTasks  ToolName = "list_async_tasks"
	ToolCancelAsyncTask ToolName = "cancel_async_task"

	// Fork the current sandbox workspace (CoW when the OS allows it). Runs in
	// the worker; the child gets a repaired identity before it accepts work.
	ToolForkSandbox ToolName = "fork_sandbox"

	// Used only by the scripted mock plan; never offered to a real model.
	ToolExaSearch ToolName = "exa_search"
	ToolContext7  ToolName = "context7_query"
)

// ToolCall is what the agent loop decides; sent over HTTP to the sandbox worker.
type ToolCall struct {
	ID        string
	SessionID string
	Turn      int
	Name      ToolName
	Arguments map[string]string
}

type ToolResult struct {
	CallID    string
	Name      ToolName
	Output    string
	Error     string
	StartedAt time.Time
	EndedAt   time.Time
	SandboxID string
}

// AgentTurn = one model step. Real agents often emit several ToolCalls at once.
type AgentTurn struct {
	Index int
	Calls []ToolCall
}
