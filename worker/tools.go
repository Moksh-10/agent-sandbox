package worker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

// Limits keep one tool call from flooding the model's context or the box.
const (
	maxOutputBytes      = 32 << 10
	defaultReadLines    = 400
	maxGrepLines        = 100
	maxListEntries      = 500
	defaultShellTimeout = 30 * time.Second
	maxShellTimeout     = 120 * time.Second
	grepTimeout         = 20 * time.Second
)

type handler func(workspace string, args map[string]string) (string, error)

var handlers = map[types.ToolName]handler{
	types.ToolListDir:   listDir,
	types.ToolRead:      readFile,
	types.ToolWrite:     writeFile,
	types.ToolEdit:      editFile,
	types.ToolGrep:      grep,
	types.ToolShell:     shell,
	types.ToolComputer:  computer,
	types.ToolExaSearch: mockSearch("exa", 80*time.Millisecond),
	types.ToolContext7:  mockSearch("context7", 60*time.Millisecond),
	// fork_sandbox needs the Poller (child poll loop); stub here so the
	// advertised tool always has a handler. Poller.execute overrides this.
	types.ToolForkSandbox: forkStub,
}

func forkStub(string, map[string]string) (string, error) {
	return "", errors.New("fork_sandbox must run through the worker poller (no control URL in this path)")
}

// dummySecrets are injected into the cleaned shell environment. Real values
// never live here — only sbds_ dummies (see secrets/ + egress/).
var dummySecrets map[string]string

// SetDummySecrets configures placeholder env vars for shell commands.
func SetDummySecrets(m map[string]string) { dummySecrets = m }

// RunTool executes one call inside workspace. Failures come back as errMsg
// (not a Go error) because they are data for the model, not for the worker.
func RunTool(workspace string, call types.ToolCall) (output, errMsg string) {
	h, ok := handlers[call.Name]
	if !ok {
		return "", "unknown tool: " + string(call.Name)
	}
	out, err := h(workspace, call.Arguments)
	out = tools.Truncate(sanitizeOutput(out), maxOutputBytes)
	if err != nil {
		return out, err.Error()
	}
	return out, ""
}

// ---- path containment -------------------------------------------------

// resolve maps a model-supplied path to a real path and refuses anything that
// ends up outside the workspace, including via ".." or symlinks.
func resolve(workspace, p string) (string, error) {
	root, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if strings.TrimSpace(p) == "" {
		p = "."
	}
	full := p
	if !filepath.IsAbs(full) {
		full = filepath.Join(root, full)
	}
	full = evalExisting(filepath.Clean(full))

	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q is outside the workspace; use a path relative to the workspace root", p)
	}
	return full, nil
}

// evalExisting resolves symlinks for the longest existing prefix of path and
// re-attaches the not-yet-existing remainder (so new files can be created).
func evalExisting(path string) string {
	var rest []string
	cur := path
	for {
		if _, err := os.Lstat(cur); err == nil {
			if real, err := filepath.EvalSymlinks(cur); err == nil {
				cur = real
			}
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
	return filepath.Join(append([]string{cur}, rest...)...)
}

func display(workspace, full string) string {
	root, _ := filepath.Abs(workspace)
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if rel, err := filepath.Rel(root, full); err == nil {
		return rel
	}
	return full
}

// ---- tools ------------------------------------------------------------

func listDir(workspace string, args map[string]string) (string, error) {
	dir, err := resolve(workspace, args["path"])
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, e := range entries {
		if i == maxListEntries {
			fmt.Fprintf(&b, "... %d more entries not shown\n", len(entries)-i)
			break
		}
		b.WriteString(e.Name())
		if e.IsDir() {
			b.WriteByte('/')
		}
		b.WriteByte('\n')
	}
	if b.Len() == 0 {
		return "(empty directory)", nil
	}
	return b.String(), nil
}

func readFile(workspace string, args map[string]string) (string, error) {
	path, err := resolve(workspace, args["path"])
	if err != nil {
		return "", err
	}
	start := atoiDefault(args["start_line"], 1)
	if start < 1 {
		start = 1
	}
	limit := atoiDefault(args["max_lines"], defaultReadLines)
	if limit < 1 {
		limit = defaultReadLines
	}

	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.IsDir() {
		return "", fmt.Errorf("%s is a directory; use list_dir", display(workspace, path))
	}
	head := make([]byte, 512)
	n, _ := f.Read(head)
	if bytes.IndexByte(head[:n], 0) >= 0 {
		return "", fmt.Errorf("%s looks like a binary file", display(workspace, path))
	}
	if _, err := f.Seek(0, 0); err != nil {
		return "", err
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var b strings.Builder
	line, shown := 0, 0
	for sc.Scan() {
		line++
		if line < start || shown >= limit {
			continue
		}
		fmt.Fprintf(&b, "%6d\t%s\n", line, sc.Text())
		shown++
	}
	if err := sc.Err(); err != nil {
		return b.String(), fmt.Errorf("reading %s: %w", display(workspace, path), err)
	}
	if line == 0 {
		return "(empty file)", nil
	}
	if shown == 0 {
		return "", fmt.Errorf("start_line %d is past the end of the file (%d lines)", start, line)
	}
	if start+shown-1 < line {
		fmt.Fprintf(&b, "[showing lines %d-%d of %d; pass start_line=%d to continue]\n", start, start+shown-1, line, start+shown)
	}
	return b.String(), nil
}

func writeFile(workspace string, args map[string]string) (string, error) {
	path, err := resolve(workspace, args["path"])
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	content := args["content"]
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), display(workspace, path)), nil
}

func editFile(workspace string, args map[string]string) (string, error) {
	path, err := resolve(workspace, args["path"])
	if err != nil {
		return "", err
	}
	old, repl := args["old_string"], args["new_string"]
	if old == "" {
		return "", errors.New("old_string must not be empty; use write_file to create a file")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	content := string(data)
	switch n := strings.Count(content, old); {
	case n == 0:
		return "", fmt.Errorf("old_string not found in %s; read the file again and copy the text exactly, including whitespace", display(workspace, path))
	case n > 1:
		return "", fmt.Errorf("old_string matches %d times in %s; include more surrounding lines so it matches exactly once", n, display(workspace, path))
	}
	updated := strings.Replace(content, old, repl, 1)
	if err := os.WriteFile(path, []byte(updated), info.Mode().Perm()); err != nil {
		return "", err
	}
	return "edited " + display(workspace, path), nil
}

func grep(workspace string, args map[string]string) (string, error) {
	pattern := args["pattern"]
	if pattern == "" {
		return "", errors.New("pattern must not be empty")
	}
	target, err := resolve(workspace, args["path"])
	if err != nil {
		return "", err
	}
	rel := display(workspace, target)

	var cmd *exec.Cmd
	ctx, cancel := context.WithTimeout(context.Background(), grepTimeout)
	defer cancel()
	if rg, err := exec.LookPath("rg"); err == nil {
		cmd = exec.CommandContext(ctx, rg, "--line-number", "--no-heading", "--color", "never", "-e", pattern, "--", rel)
	} else {
		cmd = exec.CommandContext(ctx, "grep", "-rnE", "--exclude-dir=.git", "-e", pattern, "--", rel)
	}
	cmd.Dir = workspace
	cmd.Env = cleanEnv(os.Environ())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "(no matches)", nil
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("search timed out after %s; narrow the path or pattern", grepTimeout)
		}
		return "", fmt.Errorf("grep failed: %s", strings.TrimSpace(stderr.String()))
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) > maxGrepLines {
		extra := len(lines) - maxGrepLines
		lines = append(lines[:maxGrepLines], fmt.Sprintf("... %d more matches not shown; narrow the pattern or path", extra))
	}
	return strings.Join(lines, "\n"), nil
}

func shell(workspace string, args map[string]string) (string, error) {
	timeout := time.Duration(atoiDefault(args["timeout_seconds"], int(defaultShellTimeout/time.Second))) * time.Second
	if timeout <= 0 {
		timeout = defaultShellTimeout
	}
	if timeout > maxShellTimeout {
		timeout = maxShellTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", args["command"])
	cmd.Dir = workspace
	cmd.Env = cleanEnv(os.Environ())
	// Own process group so a timeout kills the whole tree, not just sh.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	buf := &limitedBuffer{max: 1 << 20}
	cmd.Stdout, cmd.Stderr = buf, buf

	err := cmd.Run()
	out := buf.String()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return out, fmt.Errorf("command timed out after %s", timeout)
	case err != nil:
		return out, err
	}
	return out, nil
}

func mockSearch(name string, delay time.Duration) handler {
	return func(_ string, args map[string]string) (string, error) {
		time.Sleep(delay)
		return fmt.Sprintf("[mock %s] %v", name, args), nil
	}
}

// ---- helpers ----------------------------------------------------------

// Commands run by the model must not inherit the worker's own secrets (the
// dispatch token, API keys): anything the model can run, it can print. Names
// containing these markers, and our own service settings, are removed.
var secretMarkers = []string{
	"TOKEN", "SECRET", "PASSWORD", "PASSWD", "API_KEY", "APIKEY",
	"PRIVATE_KEY", "CREDENTIAL", "AUTH", "COOKIE",
}

var internalPrefixes = []string{
	"SB_AGENT_", "SANDBOX_", "DISPATCH_", "SESSION_", "HARNESS_", "AGENT_",
	"OLLAMA_", "GATEWAY_", "EXA_", "CONTEXT7_", "ORCHESTRATOR_", "INSTABOX_",
}

func cleanEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
outer:
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		for _, p := range internalPrefixes {
			if strings.HasPrefix(upper, p) {
				continue outer
			}
		}
		for _, m := range secretMarkers {
			if strings.Contains(upper, m) {
				continue outer
			}
		}
		out = append(out, kv)
	}
	// Placeholders only — the real secret is swapped on egress, never here.
	for k, v := range dummySecrets {
		if k == "" || v == "" {
			continue
		}
		out = append(out, k+"="+v)
	}
	if proxy := os.Getenv("EGRESS_PROXY_URL"); proxy != "" {
		out = append(out, "HTTP_PROXY="+proxy, "HTTPS_PROXY="+proxy, "http_proxy="+proxy, "https_proxy="+proxy)
	}
	return out
}

// sanitizeOutput keeps binary data out of the model's context. Mostly-binary
// output is replaced by a note; a few stray bad bytes are repaired.
func sanitizeOutput(s string) string {
	if utf8.ValidString(s) && !strings.ContainsRune(s, 0) {
		return s
	}
	bad := strings.Count(s, "\x00")
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && w == 1 {
			bad++
		}
		i += w
	}
	if bad*10 > len(s) {
		return fmt.Sprintf("[binary output suppressed: %d bytes]", len(s))
	}
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "\uFFFD")
}

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return def
}

// limitedBuffer stops accumulating past max so a runaway command cannot
// exhaust worker memory; it still reports success to the writer.
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
			l.truncated = true
		} else {
			l.buf.Write(p)
		}
	} else {
		l.truncated = true
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	s := l.buf.String()
	if l.truncated {
		s += "\n[output limit reached]"
	}
	return s
}

// Capabilities lists the tools this worker can execute, for registration.
func Capabilities() []types.ToolName {
	names := make([]types.ToolName, 0, len(handlers))
	for n := range handlers {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	return names
}
