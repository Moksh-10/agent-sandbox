package tools

import (
	"strings"
	"testing"

	"github.com/Moksh-10/agent-sandbox/types"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		call    types.ToolCall
		wantErr string // substring; "" means valid
	}{
		{"valid read", types.ToolCall{Name: types.ToolRead, Arguments: map[string]string{"path": "a.go"}}, ""},
		{"valid read with ints", types.ToolCall{Name: types.ToolRead, Arguments: map[string]string{"path": "a.go", "start_line": "10", "max_lines": "5"}}, ""},
		{"list_dir needs nothing", types.ToolCall{Name: types.ToolListDir}, ""},
		{"empty content is allowed", types.ToolCall{Name: types.ToolWrite, Arguments: map[string]string{"path": "a", "content": ""}}, ""},
		{"empty new_string is allowed", types.ToolCall{Name: types.ToolEdit, Arguments: map[string]string{"path": "a", "old_string": "x", "new_string": ""}}, ""},

		{"unknown tool lists alternatives", types.ToolCall{Name: "rm_rf"}, "available tools"},
		{"mock tools are not offered to models", types.ToolCall{Name: types.ToolExaSearch}, "unknown tool"},
		{"missing path", types.ToolCall{Name: types.ToolRead}, `missing required argument "path"`},
		{"blank path counts as missing", types.ToolCall{Name: types.ToolRead, Arguments: map[string]string{"path": "  "}}, `missing required argument "path"`},
		{"empty old_string is rejected", types.ToolCall{Name: types.ToolEdit, Arguments: map[string]string{"path": "a", "old_string": "", "new_string": "y"}}, `"old_string"`},
		{"non-integer", types.ToolCall{Name: types.ToolRead, Arguments: map[string]string{"path": "a", "start_line": "ten"}}, "must be an integer"},
		{"unknown argument", types.ToolCall{Name: types.ToolShell, Arguments: map[string]string{"command": "ls", "cwd": "/"}}, "unknown argument(s): cwd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(tt.call)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("want error containing %q, got nil", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

// One correction should fix everything: the message restates the whole
// contract and what was actually sent, not just the first problem.
func TestValidateMessageRestatesTheContract(t *testing.T) {
	err := Validate(types.ToolCall{Name: types.ToolEdit, Arguments: map[string]string{"path": "a.go", "oldstring": "x"}})
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{
		`missing required argument "old_string"`,
		`missing required argument "new_string"`,
		"unknown argument(s): oldstring",
		"Required: path, old_string, new_string",
		"you provided: oldstring, path",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q:\n%s", want, err)
		}
	}
	if err := Validate(types.ToolCall{Name: types.ToolRead}); err == nil || !strings.Contains(err.Error(), "you provided: none") {
		t.Fatalf("empty call: %v", err)
	}
}

func TestKinds(t *testing.T) {
	gateway := map[types.ToolName]bool{types.ToolWebSearch: true, types.ToolResolveLibrary: true, types.ToolQueryDocs: true}
	control := map[types.ToolName]bool{
		types.ToolAwaitTools: true, types.ToolListAsyncJobs: true,
		types.ToolStartAsyncTask: true, types.ToolCheckAsyncTask: true,
		types.ToolListAsyncTasks: true, types.ToolCancelAsyncTask: true,
	}
	for _, s := range Agent() {
		want := KindSandbox
		switch {
		case gateway[s.Name]:
			want = KindGateway
		case control[s.Name]:
			want = KindControl
		}
		if s.Kind != want || KindOf(s.Name) != want {
			t.Errorf("%s kind = %s, want %s", s.Name, s.Kind, want)
		}
		if gateway[s.Name] && s.Mutates {
			t.Errorf("%s: gateway tools do not change the workspace", s.Name)
		}
	}
	for _, name := range []types.ToolName{types.ToolWrite, types.ToolEdit, types.ToolShell, types.ToolComputer} {
		if s, _ := Lookup(name); !s.Mutates {
			t.Errorf("%s must be marked as mutating so read-only mode drops it", name)
		}
	}
	for _, name := range []types.ToolName{types.ToolShell, types.ToolWebSearch, types.ToolQueryDocs} {
		if s, _ := Lookup(name); !s.Async {
			t.Errorf("%s should allow async=true", name)
		}
	}
}

func TestSchemaListsRequired(t *testing.T) {
	spec, _ := Lookup(types.ToolEdit)
	schema := spec.Schema()
	req, _ := schema["required"].([]string)
	if len(req) != 3 {
		t.Fatalf("edit_file required = %v, want 3 entries", req)
	}
	if _, ok := schema["properties"].(map[string]any)["path"]; !ok {
		t.Fatal("schema missing path property")
	}
}

func TestTruncate(t *testing.T) {
	if got := Truncate("short", 100); got != "short" {
		t.Fatalf("short text changed: %q", got)
	}
	long := strings.Repeat("a", 1000) + strings.Repeat("z", 1000)
	got := Truncate(long, 200)
	if !strings.HasPrefix(got, "aaa") || !strings.HasSuffix(got, "zzz") || !strings.Contains(got, "bytes truncated") {
		t.Fatalf("unexpected truncation: %q", got)
	}
	if len(got) > 300 {
		t.Fatalf("truncated text still %d bytes", len(got))
	}
}
