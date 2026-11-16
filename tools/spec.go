// Package tools is the single description of what the agent may call.
//
// The harness turns Specs into the tool list sent to the model; the worker or
// the gateway executes them. Keeping the contract in one place means the
// model-facing description, argument validation and the executors cannot drift
// apart.
package tools

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Moksh-10/agent-sandbox/types"
)

// Kind says where a tool executes.
type Kind string

const (
	// KindSandbox tools run in the sandbox worker, inside the workspace.
	KindSandbox Kind = "sandbox"
	// KindGateway tools run on the harness side. They need credentials, so they
	// must never run where model-written code runs.
	KindGateway Kind = "gateway"
	// KindControl tools run inside the harness loop itself (await, async tasks).
	KindControl Kind = "control"
)

type Param struct {
	Name        string
	Type        string // "string" or "integer"
	Description string
	Required    bool
	AllowEmpty  bool // a required argument may still be the empty string (e.g. file content)
}

type Spec struct {
	Name        types.ToolName
	Kind        Kind
	Description string
	Params      []Param
	// Mutates marks tools that change the workspace; read-only sessions drop them.
	Mutates bool
	// Async means the harness may start the call and keep the agent loop moving
	// without waiting for the result (OpenAI-style async tool calling). The model
	// gets a "started" acknowledgement and later pulls the real output via
	// await_tools, or the harness injects it before the next model step.
	Async bool
}

// Schema renders the spec as a JSON-schema "parameters" object.
func (s Spec) Schema() map[string]any {
	props := make(map[string]any, len(s.Params))
	var required []string
	for _, p := range s.Params {
		props[p.Name] = map[string]any{"type": p.Type, "description": p.Description}
		if p.Required {
			required = append(required, p.Name)
		}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// Agent returns every tool a real model may be offered. The harness narrows it
// to what is actually available (configured gateway keys, allowlist, read-only).
func Agent() []Spec { return specs }

func Lookup(name types.ToolName) (Spec, bool) {
	for _, s := range specs {
		if s.Name == name {
			return s, true
		}
	}
	return Spec{}, false
}

// KindOf reports where a tool runs; unknown names report KindSandbox so they
// are rejected by validation rather than routed anywhere.
func KindOf(name types.ToolName) Kind {
	if s, ok := Lookup(name); ok {
		return s.Kind
	}
	return KindSandbox
}

func Names() []string {
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, string(s.Name))
	}
	return names
}

// Validate checks a call before it is executed anywhere. The message is written
// for the model: it says what is wrong, what the full contract is, and what was
// actually provided, so one correction fixes everything instead of one argument
// per turn.
func Validate(call types.ToolCall) error {
	spec, ok := Lookup(call.Name)
	if !ok {
		return fmt.Errorf("unknown tool %q; available tools: %s", call.Name, strings.Join(Names(), ", "))
	}
	var problems []string
	known := make(map[string]bool, len(spec.Params))
	for _, p := range spec.Params {
		known[p.Name] = true
		v, present := call.Arguments[p.Name]
		missing := !present || (!p.AllowEmpty && strings.TrimSpace(v) == "")
		if missing {
			if p.Required {
				problems = append(problems, fmt.Sprintf("missing required argument %q (%s)", p.Name, p.Description))
			}
			continue
		}
		if p.Type == "integer" {
			if _, err := strconv.Atoi(strings.TrimSpace(v)); err != nil {
				problems = append(problems, fmt.Sprintf("argument %q must be an integer, got %q", p.Name, v))
			}
		}
	}
	var unknown []string
	for k := range call.Arguments {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		problems = append(problems, "unknown argument(s): "+strings.Join(unknown, ", "))
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("invalid call to %s: %s. %s", call.Name, strings.Join(problems, "; "), contract(spec, call))
}

// contract restates the full argument list and what the caller provided.
func contract(spec Spec, call types.ToolCall) string {
	var req, opt []string
	for _, p := range spec.Params {
		if p.Required {
			req = append(req, p.Name)
		} else {
			opt = append(opt, p.Name)
		}
	}
	provided := make([]string, 0, len(call.Arguments))
	for k := range call.Arguments {
		provided = append(provided, k)
	}
	sort.Strings(provided)
	if len(provided) == 0 {
		provided = []string{"none"}
	}
	out := "Required: " + strings.Join(req, ", ")
	if len(opt) > 0 {
		out += "; optional: " + strings.Join(opt, ", ")
	}
	return out + "; you provided: " + strings.Join(provided, ", ") + "."
}

var specs = []Spec{
	{
		Name:        types.ToolListDir,
		Kind:        KindSandbox,
		Description: "List the entries of a directory inside the workspace. Directories end with '/'. Use this to explore before reading files.",
		Params: []Param{
			{Name: "path", Type: "string", Description: "directory relative to the workspace root; defaults to '.'"},
		},
	},
	{
		Name:        types.ToolRead,
		Kind:        KindSandbox,
		Description: "Read a text file from the workspace. Long files are truncated; use start_line and max_lines to page through them. Output lines are prefixed with their line number. Do not use it to search; use grep for that.",
		Params: []Param{
			{Name: "path", Type: "string", Description: "file path relative to the workspace root", Required: true},
			{Name: "start_line", Type: "integer", Description: "1-based first line to return (default 1)"},
			{Name: "max_lines", Type: "integer", Description: "maximum number of lines to return (default 400)"},
		},
	},
	{
		Name:        types.ToolWrite,
		Kind:        KindSandbox,
		Mutates:     true,
		Description: "Create or overwrite a file in the workspace with the given content. Parent directories are created. Prefer edit_file for changing an existing file.",
		Params: []Param{
			{Name: "path", Type: "string", Description: "file path relative to the workspace root", Required: true},
			{Name: "content", Type: "string", Description: "complete new file content", Required: true, AllowEmpty: true},
		},
	},
	{
		Name:        types.ToolEdit,
		Kind:        KindSandbox,
		Mutates:     true,
		Description: "Replace one exact occurrence of old_string with new_string in an existing file. Fails if old_string is not found or matches more than once; include enough surrounding context to make it unique.",
		Params: []Param{
			{Name: "path", Type: "string", Description: "file path relative to the workspace root", Required: true},
			{Name: "old_string", Type: "string", Description: "exact text to replace, including whitespace", Required: true},
			{Name: "new_string", Type: "string", Description: "replacement text (may be empty to delete)", Required: true, AllowEmpty: true},
		},
	},
	{
		Name:        types.ToolGrep,
		Kind:        KindSandbox,
		Description: "Search file contents under the workspace with a regular expression. Returns up to 100 matching lines as path:line:text. To find files by name use list_dir or shell.",
		Params: []Param{
			{Name: "pattern", Type: "string", Description: "regular expression to search for", Required: true},
			{Name: "path", Type: "string", Description: "file or directory to search, relative to the workspace root (default '.')"},
		},
	},
	{
		Name:        types.ToolShell,
		Kind:        KindSandbox,
		Mutates:     true,
		Async:       true,
		Description: "Run a shell command with the workspace as the working directory. Returns combined stdout and stderr plus the exit status. Commands are killed after the timeout; do not start long-running servers. Do not use it just to read or search files; use read_file and grep. Pass async=true to keep working while it runs; then call await_tools for the real output.",
		Params: []Param{
			{Name: "command", Type: "string", Description: "command line passed to sh -c", Required: true},
			{Name: "timeout_seconds", Type: "integer", Description: "kill the command after this many seconds (default 30, max 120)"},
			{Name: "async", Type: "string", Description: "if 'true', start the command and continue without waiting"},
		},
	},
	{
		Name:        types.ToolForkSandbox,
		Kind:        KindSandbox,
		Mutates:     true,
		Description: "Fork this sandbox into a child with a copy-on-write (or copied) workspace. The child gets a new id and a repaired identity (reseeds entropy, new hostname) before it accepts work — so it does not keep believing it is the parent. Use when you want to try a risky change without touching the current tree. Returns child_id and the identity summary.",
		Params: []Param{
			{Name: "label", Type: "string", Description: "optional short label for the child workspace directory"},
		},
	},
	{
		Name:        types.ToolComputer,
		Kind:        KindSandbox,
		Mutates:     true,
		Description: "Computer use (Anthropic/OpenAI-style): drive a 1280×720 virtual desktop in the sandbox via screenshot + mouse/keyboard. Always screenshot (or rely on the post-action screenshot) before the next click. Coordinates are screenshot pixels, origin top-left — never relative to a zoom crop. Prefer left_click then type. End a short action group by checking the returned screenshot description. Writes .agent/desktop.png.",
		Params: []Param{
			{Name: "action", Type: "string", Description: "screenshot | cursor_position | wait | mouse_move | left_click | right_click | double_click | left_click_drag | type | key | scroll | zoom", Required: true},
			{Name: "coordinate", Type: "string", Description: "x,y in screenshot pixels (preferred). Alternatives: separate x and y args."},
			{Name: "x", Type: "integer", Description: "x pixel (alternative to coordinate)"},
			{Name: "y", Type: "integer", Description: "y pixel (alternative to coordinate)"},
			{Name: "start_coordinate", Type: "string", Description: "x,y start for left_click_drag"},
			{Name: "start_x", Type: "integer", Description: "drag start x (alternative to start_coordinate)"},
			{Name: "start_y", Type: "integer", Description: "drag start y"},
			{Name: "text", Type: "string", Description: "for type: literal text; for key: Return, Tab, BackSpace, Escape, or ctrl+s"},
			{Name: "scroll_direction", Type: "string", Description: "up | down | left | right"},
			{Name: "scroll_amount", Type: "integer", Description: "scroll-wheel clicks (default 3, max 100)"},
			{Name: "scroll_y", Type: "integer", Description: "legacy: negative = up, positive = down"},
			{Name: "duration", Type: "integer", Description: "wait duration in seconds (max 30)"},
			{Name: "region", Type: "string", Description: "zoom crop as x0,y0,x1,y1 in full-display coordinates"},
			{Name: "x0", Type: "integer", Description: "zoom left"},
			{Name: "y0", Type: "integer", Description: "zoom top"},
			{Name: "x1", Type: "integer", Description: "zoom right"},
			{Name: "y1", Type: "integer", Description: "zoom bottom"},
		},
	},
	{
		Name:        types.ToolWebSearch,
		Kind:        KindGateway,
		Async:       true,
		Description: "Search the web for current information and return the most relevant excerpts with their URLs. Use it for facts that may have changed, error messages, or topics not in the workspace. Do not use it to look up library API documentation (use resolve_library_id and query_docs) or to inspect workspace files. Pass async=true to keep working while the search runs; then await_tools.",
		Params: []Param{
			{Name: "query", Type: "string", Description: "a natural-language description of what you are looking for", Required: true},
			{Name: "num_results", Type: "integer", Description: "how many results to return, 1-10 (default 5)"},
			{Name: "include_domains", Type: "string", Description: "optional comma-separated domains or domain/path prefixes to restrict results to, e.g. 'go.dev,pkg.go.dev'"},
			{Name: "async", Type: "string", Description: "if 'true', start the search and continue without waiting"},
		},
	},
	{
		Name:        types.ToolResolveLibrary,
		Kind:        KindGateway,
		Description: "Find the documentation id of a programming library or framework. Call this first, then pass the chosen id to query_docs. Returns the best matches with ids shaped like /org/project.",
		Params: []Param{
			{Name: "libraryName", Type: "string", Description: "the library or framework name, e.g. 'react' or 'net/http'", Required: true},
			{Name: "query", Type: "string", Description: "what you want to do with it; used to rank the matches", Required: true},
		},
	},
	{
		Name:        types.ToolQueryDocs,
		Kind:        KindGateway,
		Async:       true,
		Description: "Fetch up-to-date documentation and code examples for a library, for a specific question. Requires a library id from resolve_library_id. Ask one focused question per call. Pass async=true to keep working while docs load; then await_tools.",
		Params: []Param{
			{Name: "libraryId", Type: "string", Description: "an id returned by resolve_library_id, shaped like /org/project", Required: true},
			{Name: "query", Type: "string", Description: "the specific question or task, e.g. 'how do I set a request timeout'", Required: true},
			{Name: "async", Type: "string", Description: "if 'true', start the fetch and continue without waiting"},
		},
	},
	{
		Name:        types.ToolAwaitTools,
		Kind:        KindControl,
		Description: "Wait for one or more async tool jobs to finish and return their real outputs. Use after starting async tools (web_search, query_docs, shell) when you need the results before continuing. Omit call_ids to wait for every outstanding job.",
		Params: []Param{
			{Name: "call_ids", Type: "string", Description: "optional comma-separated tool call ids to wait for; empty = all running jobs"},
			{Name: "timeout_seconds", Type: "integer", Description: "give up after this many seconds (default 120)"},
		},
	},
	{
		Name:        types.ToolListAsyncJobs,
		Kind:        KindControl,
		Description: "List outstanding and recently finished async tool jobs for this session (call id, tool name, status).",
		Params:      nil,
	},
	{
		Name:        types.ToolStartAsyncTask,
		Kind:        KindControl,
		Description: "Start a background subagent on a goal and return immediately with a task id. The subagent can use the same tools (except nesting more tasks). Use check_async_task / list_async_tasks to collect the result while you keep talking to the user.",
		Params: []Param{
			{Name: "goal", Type: "string", Description: "what the background subagent should accomplish", Required: true},
			{Name: "readonly", Type: "string", Description: "if 'true', the subagent cannot mutate the workspace"},
		},
	},
	{
		Name:        types.ToolCheckAsyncTask,
		Kind:        KindControl,
		Description: "Get the status of a background subagent task started with start_async_task. When status is completed or failed, the result field has the outcome.",
		Params: []Param{
			{Name: "task_id", Type: "string", Description: "id returned by start_async_task", Required: true},
		},
	},
	{
		Name:        types.ToolListAsyncTasks,
		Kind:        KindControl,
		Description: "List every background subagent task and its status (running, completed, failed, cancelled).",
		Params:      nil,
	},
	{
		Name:        types.ToolCancelAsyncTask,
		Kind:        KindControl,
		Description: "Cancel a running background subagent task.",
		Params: []Param{
			{Name: "task_id", Type: "string", Description: "id returned by start_async_task", Required: true},
		},
	},
}
