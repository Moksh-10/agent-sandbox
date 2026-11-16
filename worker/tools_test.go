package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

func run(t *testing.T, ws string, name types.ToolName, args map[string]string) (string, string) {
	t.Helper()
	return RunTool(ws, types.ToolCall{ID: "t", Name: name, Arguments: args})
}

func write(t *testing.T, ws, rel, content string) {
	t.Helper()
	p := filepath.Join(ws, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEverySandboxToolHasAHandler(t *testing.T) {
	for _, s := range tools.Agent() {
		_, has := handlers[s.Name]
		switch s.Kind {
		case tools.KindSandbox:
			if !has {
				t.Errorf("tool %s is advertised to the model but has no handler", s.Name)
			}
		case tools.KindGateway:
			// Credentialed tools must never be runnable inside the sandbox.
			if has {
				t.Errorf("gateway tool %s must not have a sandbox handler", s.Name)
			}
		}
	}
}

func TestShellDoesNotInheritWorkerSecrets(t *testing.T) {
	t.Setenv("SB_AGENT_TOKEN", "dispatch-token-value")
	t.Setenv("EXA_API_KEY", "exa-key-value")
	t.Setenv("MY_SERVICE_PASSWORD", "pw-value")
	t.Setenv("GITHUB_AUTH_HEADER", "auth-value")
	t.Setenv("HARMLESS_SETTING", "visible-value")

	out, errMsg := run(t, t.TempDir(), types.ToolShell, map[string]string{"command": "env"})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	for _, secret := range []string{"dispatch-token-value", "exa-key-value", "pw-value", "auth-value"} {
		if strings.Contains(out, secret) {
			t.Errorf("the shell tool exposed %q to the model", secret)
		}
	}
	if !strings.Contains(out, "visible-value") || !strings.Contains(out, "PATH=") {
		t.Fatalf("ordinary environment should still be available:\n%s", out)
	}
}

func TestCleanEnv(t *testing.T) {
	in := []string{"PATH=/bin", "HOME=/h", "SB_AGENT_TOKEN=x", "sandbox_workspace=/w", "aws_secret_access_key=y", "LANG=C", "WEIRD"}
	got := cleanEnv(in)
	want := map[string]bool{"PATH=/bin": true, "HOME=/h": true, "LANG=C": true, "WEIRD": true}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for _, kv := range got {
		if !want[kv] {
			t.Errorf("unexpected variable kept: %s", kv)
		}
	}
}

func TestBinaryOutputIsSuppressed(t *testing.T) {
	ws := t.TempDir()
	out, _ := run(t, ws, types.ToolShell, map[string]string{"command": "head -c 2000 /dev/urandom"})
	if !strings.Contains(out, "binary output suppressed") {
		t.Fatalf("binary output reached the model: %d bytes", len(out))
	}
	// A stray bad byte in otherwise normal text is repaired, not suppressed.
	out, _ = run(t, ws, types.ToolShell, map[string]string{"command": `printf 'hello \377 world'`})
	if !strings.Contains(out, "hello") || !strings.Contains(out, "world") || strings.Contains(out, "suppressed") {
		t.Fatalf("out = %q", out)
	}
}

func TestWorkspaceContainment(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	write(t, outside, "secret.txt", "top secret")
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{
		"parent traversal": "../secret.txt",
		"absolute outside": filepath.Join(outside, "secret.txt"),
		"symlink escape":   "link/secret.txt",
	} {
		t.Run(name, func(t *testing.T) {
			out, errMsg := run(t, ws, types.ToolRead, map[string]string{"path": path})
			if !strings.Contains(errMsg, "outside the workspace") {
				t.Fatalf("want containment error, got out=%q err=%q", out, errMsg)
			}
			if strings.Contains(out, "top secret") {
				t.Fatal("leaked file contents")
			}
		})
	}

	// Writes are fenced the same way, including new files under an escaping symlink.
	if _, errMsg := run(t, ws, types.ToolWrite, map[string]string{"path": "link/new.txt", "content": "x"}); !strings.Contains(errMsg, "outside the workspace") {
		t.Fatalf("write through symlink not blocked: %q", errMsg)
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); err == nil {
		t.Fatal("file was created outside the workspace")
	}
}

func TestAbsolutePathInsideWorkspaceIsAllowed(t *testing.T) {
	ws := t.TempDir()
	write(t, ws, "a.txt", "hello\n")
	real, _ := filepath.EvalSymlinks(ws)
	out, errMsg := run(t, ws, types.ToolRead, map[string]string{"path": filepath.Join(real, "a.txt")})
	if errMsg != "" || !strings.Contains(out, "hello") {
		t.Fatalf("out=%q err=%q", out, errMsg)
	}
}

func TestReadFilePaging(t *testing.T) {
	ws := t.TempDir()
	var sb strings.Builder
	for i := 1; i <= 10; i++ {
		sb.WriteString("line" + string(rune('0'+i%10)) + "\n")
	}
	write(t, ws, "f.txt", sb.String())

	out, errMsg := run(t, ws, types.ToolRead, map[string]string{"path": "f.txt", "start_line": "3", "max_lines": "2"})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "     3\tline3") || !strings.Contains(out, "     4\tline4") || strings.Contains(out, "line5") {
		t.Fatalf("wrong window:\n%s", out)
	}
	if !strings.Contains(out, "start_line=5") {
		t.Fatalf("missing continuation hint:\n%s", out)
	}

	if _, errMsg := run(t, ws, types.ToolRead, map[string]string{"path": "f.txt", "start_line": "99"}); !strings.Contains(errMsg, "past the end") {
		t.Fatalf("want past-the-end error, got %q", errMsg)
	}
}

func TestReadFileRejectsBinaryAndDirectories(t *testing.T) {
	ws := t.TempDir()
	write(t, ws, "bin.dat", "ab\x00cd")
	if err := os.Mkdir(filepath.Join(ws, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, errMsg := run(t, ws, types.ToolRead, map[string]string{"path": "bin.dat"}); !strings.Contains(errMsg, "binary") {
		t.Fatalf("binary: %q", errMsg)
	}
	if _, errMsg := run(t, ws, types.ToolRead, map[string]string{"path": "d"}); !strings.Contains(errMsg, "list_dir") {
		t.Fatalf("directory: %q", errMsg)
	}
}

func TestWriteCreatesParents(t *testing.T) {
	ws := t.TempDir()
	out, errMsg := run(t, ws, types.ToolWrite, map[string]string{"path": "a/b/c.txt", "content": "hi"})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "a/b/c.txt") {
		t.Fatalf("output should name the relative path: %q", out)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "a/b/c.txt")); string(b) != "hi" {
		t.Fatalf("content = %q", b)
	}
}

func TestEditFile(t *testing.T) {
	ws := t.TempDir()
	write(t, ws, "f.go", "alpha\nbeta\nbeta\n")

	if _, errMsg := run(t, ws, types.ToolEdit, map[string]string{"path": "f.go", "old_string": "gamma", "new_string": "x"}); !strings.Contains(errMsg, "not found") {
		t.Fatalf("missing text: %q", errMsg)
	}
	if _, errMsg := run(t, ws, types.ToolEdit, map[string]string{"path": "f.go", "old_string": "beta", "new_string": "x"}); !strings.Contains(errMsg, "matches 2 times") {
		t.Fatalf("ambiguous text: %q", errMsg)
	}
	if _, errMsg := run(t, ws, types.ToolEdit, map[string]string{"path": "f.go", "old_string": "alpha", "new_string": "ALPHA"}); errMsg != "" {
		t.Fatal(errMsg)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "f.go")); string(b) != "ALPHA\nbeta\nbeta\n" {
		t.Fatalf("content = %q", b)
	}
	// A failed edit must leave the file untouched.
	if _, errMsg := run(t, ws, types.ToolEdit, map[string]string{"path": "f.go", "old_string": "beta", "new_string": "x"}); errMsg == "" {
		t.Fatal("ambiguous edit should fail")
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "f.go")); string(b) != "ALPHA\nbeta\nbeta\n" {
		t.Fatalf("failed edit modified the file: %q", b)
	}
}

func TestListDir(t *testing.T) {
	ws := t.TempDir()
	write(t, ws, "b.txt", "")
	write(t, ws, "sub/x.txt", "")

	out, errMsg := run(t, ws, types.ToolListDir, nil)
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if !strings.Contains(out, "b.txt\n") || !strings.Contains(out, "sub/\n") {
		t.Fatalf("listing = %q", out)
	}
	if out, _ := run(t, ws, types.ToolListDir, map[string]string{"path": "sub"}); !strings.Contains(out, "x.txt") {
		t.Fatalf("sub listing = %q", out)
	}
	empty := filepath.Join(ws, "empty")
	_ = os.Mkdir(empty, 0o755)
	if out, _ := run(t, ws, types.ToolListDir, map[string]string{"path": "empty"}); !strings.Contains(out, "empty directory") {
		t.Fatalf("empty listing = %q", out)
	}
}

func TestGrep(t *testing.T) {
	ws := t.TempDir()
	write(t, ws, "a.go", "package a\nfunc Hello() {}\n")
	write(t, ws, "b.go", "package b\n")

	out, errMsg := run(t, ws, types.ToolGrep, map[string]string{"pattern": "func Hel+o"})
	if errMsg != "" || !strings.Contains(out, "a.go") || strings.Contains(out, "b.go") {
		t.Fatalf("out=%q err=%q", out, errMsg)
	}
	if out, errMsg := run(t, ws, types.ToolGrep, map[string]string{"pattern": "nomatchanywhere"}); errMsg != "" || !strings.Contains(out, "no matches") {
		t.Fatalf("no-match: out=%q err=%q", out, errMsg)
	}
	if _, errMsg := run(t, ws, types.ToolGrep, map[string]string{"pattern": "(unclosed"}); errMsg == "" {
		t.Fatal("invalid regex should be reported to the model")
	}
	// The pattern is passed as an argument, never through a shell.
	if _, errMsg := run(t, ws, types.ToolGrep, map[string]string{"pattern": "x'; touch pwned; '"}); strings.Contains(errMsg, "sh:") {
		t.Fatalf("pattern reached a shell: %q", errMsg)
	}
	if _, err := os.Stat(filepath.Join(ws, "pwned")); err == nil {
		t.Fatal("shell injection through grep pattern")
	}
}

func TestShell(t *testing.T) {
	ws := t.TempDir()
	out, errMsg := run(t, ws, types.ToolShell, map[string]string{"command": "echo hi; pwd -P"})
	if errMsg != "" || !strings.Contains(out, "hi") {
		t.Fatalf("out=%q err=%q", out, errMsg)
	}
	real, _ := filepath.EvalSymlinks(ws)
	if !strings.Contains(out, real) {
		t.Fatalf("command did not run in the workspace: %q", out)
	}

	out, errMsg = run(t, ws, types.ToolShell, map[string]string{"command": "echo boom >&2; exit 3"})
	if !strings.Contains(errMsg, "exit status 3") || !strings.Contains(out, "boom") {
		t.Fatalf("failure should carry output and status: out=%q err=%q", out, errMsg)
	}
}

func TestShellTimeoutKillsProcessTree(t *testing.T) {
	ws := t.TempDir()
	start := time.Now()
	_, errMsg := run(t, ws, types.ToolShell, map[string]string{"command": "sleep 30 & sleep 30", "timeout_seconds": "1"})
	if !strings.Contains(errMsg, "timed out") {
		t.Fatalf("err = %q", errMsg)
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("timeout took %s; the process tree was not killed", elapsed)
	}
}

func TestLargeOutputIsTruncated(t *testing.T) {
	ws := t.TempDir()
	out, errMsg := run(t, ws, types.ToolShell, map[string]string{"command": "head -c 200000 /dev/zero | tr '\\0' 'x'"})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if len(out) > maxOutputBytes+200 || !strings.Contains(out, "truncated") {
		t.Fatalf("output not capped: %d bytes", len(out))
	}
}

func TestUnknownTool(t *testing.T) {
	if _, errMsg := run(t, t.TempDir(), "nope", nil); !strings.Contains(errMsg, "unknown tool") {
		t.Fatalf("err = %q", errMsg)
	}
}
