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

// transparent proxy - to impelement in future (https://boxd.sh/blog/a-secret-the-machine-never-has)
// func (s *Substitutor) replaceLiterals(input []byte) []byte {
//     out := make([]byte, 0, len(input))

//     for i := 0; i < len(input); {
//         replaced := false

//         for _, token := range s.tokens {
//             if bytes.HasPrefix(input[i:], token.Dummy) {
//                 out = append(out, token.Value...)
//                 i += len(token.Dummy)
//                 replaced = true
//                 break
//             }
//         }

//         if replaced {
//             continue
//         }

//         out = append(out, input[i])
//         i++
//     }

//     return out
// }
