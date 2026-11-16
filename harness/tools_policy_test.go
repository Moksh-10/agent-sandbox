package harness

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

// fakeGateway stands in for the credentialed tools.
type fakeGateway struct {
	enabled map[types.ToolName]bool
	mu      sync.Mutex
	calls   []types.ToolCall
	delay   time.Duration
	onCall  func()
}

func gatewayWith(names ...types.ToolName) *fakeGateway {
	g := &fakeGateway{enabled: map[types.ToolName]bool{}}
	for _, n := range names {
		g.enabled[n] = true
	}
	return g
}

func (g *fakeGateway) Has(n types.ToolName) bool { return g.enabled[n] }

func (g *fakeGateway) Execute(_ context.Context, c types.ToolCall) types.ToolResult {
	g.mu.Lock()
	g.calls = append(g.calls, c)
	hook, delay := g.onCall, g.delay
	g.mu.Unlock()
	if hook != nil {
		hook()
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	return types.ToolResult{CallID: c.ID, Name: c.Name, Output: "gateway answer for " + c.Arguments["query"]}
}

func toolNamesOf(req llm.Request) []string {
	var out []string
	for _, t := range req.Tools {
		out = append(out, t.Name)
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestGatewayToolsRunWithoutProvisioningASandbox(t *testing.T) {
	e := newEnv(t,
		use(call("web_search", map[string]any{"query": "go 1.23 iterators"})),
		say("Iterators landed in 1.23."),
	)
	gw := gatewayWith(types.ToolWebSearch)
	e.r.Gateway = gw
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	if e.hands.allocs != 0 || len(e.hands.executed) != 0 {
		t.Fatalf("a web search must not touch the sandbox: allocs=%d executed=%d", e.hands.allocs, len(e.hands.executed))
	}
	if len(gw.calls) != 1 || gw.calls[0].Arguments["query"] != "go 1.23 iterators" {
		t.Fatalf("gateway calls = %+v", gw.calls)
	}
	second := e.provider.requests[1].Messages
	last := second[len(second)-1]
	if last.Role != llm.RoleTool || last.ToolName != "web_search" || !strings.Contains(last.Content, "gateway answer") {
		t.Fatalf("result not fed back: %+v", last)
	}
}

func TestMixedTurnRoutesEachCallToItsExecutor(t *testing.T) {
	e := newEnv(t,
		use(
			call("web_search", map[string]any{"query": "q"}),
			call("read_file", map[string]any{"path": "hello.txt"}),
			call("list_dir", map[string]any{"path": "."}),
		),
		say("done"),
	)
	gw := gatewayWith(types.ToolWebSearch)
	e.r.Gateway = gw
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	if e.hands.allocs != 1 || len(e.hands.executed) != 2 || len(gw.calls) != 1 {
		t.Fatalf("allocs=%d sandbox calls=%d gateway calls=%d", e.hands.allocs, len(e.hands.executed), len(gw.calls))
	}
	// Results come back in the order the model asked, whichever executor ran them.
	msgs := e.provider.requests[1].Messages
	var names []string
	for _, m := range msgs {
		if m.Role == llm.RoleTool {
			names = append(names, m.ToolName)
		}
	}
	if strings.Join(names, ",") != "web_search,read_file,list_dir" {
		t.Fatalf("result order = %v", names)
	}
}

func TestSandboxFailureDoesNotBlockGatewayResults(t *testing.T) {
	e := newEnv(t,
		use(call("web_search", map[string]any{"query": "q"}), call("read_file", map[string]any{"path": "hello.txt"})),
		say("done"),
	)
	e.r.Gateway = gatewayWith(types.ToolWebSearch)
	e.hands.exec = func(int, types.ToolCall) (types.ToolResult, error) {
		return types.ToolResult{}, context.DeadlineExceeded
	}
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	msgs := e.provider.requests[1].Messages
	var search, read string
	for _, m := range msgs {
		switch m.ToolName {
		case "web_search":
			search = m.Content
		case "read_file":
			read = m.Content
		}
	}
	if !strings.Contains(search, "gateway answer") || !strings.Contains(read, "did not respond") {
		t.Fatalf("search=%q read=%q", search, read)
	}
}

func TestOnlyConfiguredToolsAreOfferedAndDescribed(t *testing.T) {
	// No gateway keys: the model must not hear about web or docs tools.
	e := newEnv(t, say("ok"))
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	req := e.provider.requests[0]
	for _, n := range []string{"web_search", "resolve_library_id", "query_docs"} {
		if contains(toolNamesOf(req), n) {
			t.Errorf("%s offered without credentials", n)
		}
	}
	if sys := req.Messages[0].Content; strings.Contains(sys, "web_search") || strings.Contains(sys, "query_docs") {
		t.Errorf("system prompt mentions tools that are not offered:\n%s", sys)
	}
	if !contains(toolNamesOf(req), "read_file") || !contains(toolNamesOf(req), "shell") {
		t.Fatalf("sandbox tools missing: %v", toolNamesOf(req))
	}

	// With keys: tools and prompt guidance appear together.
	e = newEnv(t, say("ok"))
	e.r.Gateway = gatewayWith(types.ToolWebSearch, types.ToolResolveLibrary, types.ToolQueryDocs)
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	req = e.provider.requests[0]
	for _, n := range []string{"web_search", "resolve_library_id", "query_docs"} {
		if !contains(toolNamesOf(req), n) {
			t.Errorf("%s not offered", n)
		}
	}
	sys := req.Messages[0].Content
	if !strings.Contains(sys, "web_search") || !strings.Contains(sys, "resolve_library_id first") {
		t.Errorf("prompt lacks guidance for the offered tools:\n%s", sys)
	}
}

func TestCallingAnUnofferedToolIsRejected(t *testing.T) {
	e := newEnv(t,
		use(call("web_search", map[string]any{"query": "q"})), // no gateway configured
		say("fine"),
	)
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	if len(e.hands.executed) != 0 {
		t.Fatal("an unavailable tool reached an executor")
	}
	msgs := e.provider.requests[1].Messages
	got := msgs[len(msgs)-1].Content
	if !strings.Contains(got, "not available in this session") || !strings.Contains(got, "read_file") {
		t.Fatalf("model should be told what it can use: %q", got)
	}
}

func TestReadOnlyModeRemovesMutatingTools(t *testing.T) {
	e := newEnv(t,
		use(call("write_file", map[string]any{"path": "pwned.txt", "content": "x"}), call("shell", map[string]any{"command": "touch pwned2"})),
		say("could not"),
	)
	e.r.Config.ReadOnly = true
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	offered := toolNamesOf(e.provider.requests[0])
	for _, n := range []string{"write_file", "edit_file", "shell"} {
		if contains(offered, n) {
			t.Errorf("%s offered in read-only mode", n)
		}
	}
	if !contains(offered, "read_file") || !contains(offered, "grep") {
		t.Fatalf("read tools missing: %v", offered)
	}
	if !strings.Contains(e.provider.requests[0].Messages[0].Content, "read-only") {
		t.Error("prompt should tell the model the session is read-only")
	}
	// Even if the model ignores the tool list, nothing runs.
	for _, f := range []string{"pwned.txt", "pwned2"} {
		if _, err := os.Stat(filepath.Join(e.hands.workspace, f)); err == nil {
			t.Errorf("%s was created in read-only mode", f)
		}
	}
	if len(e.hands.executed) != 0 {
		t.Fatalf("mutating calls reached the sandbox: %+v", e.hands.executed)
	}
}

func TestToolAllowlist(t *testing.T) {
	e := newEnv(t, say("ok"))
	e.r.Config.ToolAllowlist = []types.ToolName{types.ToolRead, types.ToolGrep}
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	if got := toolNamesOf(e.provider.requests[0]); strings.Join(got, ",") != "read_file,grep" {
		t.Fatalf("offered = %v", got)
	}
}

func TestOfferedToolsMatchWhatTheAgentSees(t *testing.T) {
	e := newEnv(t)
	e.r.Gateway = gatewayWith(types.ToolWebSearch)
	got := toolNames(e.r.offeredTools())
	if !contains(got, "web_search") || contains(got, "query_docs") {
		t.Fatalf("offered = %v", got)
	}
}

// ---- context compaction ----------------------------------------------------

func msgs(sizes ...int) []llm.Message {
	out := []llm.Message{{Role: llm.RoleSystem, Content: "system"}, {Role: llm.RoleUser, Content: "task"}}
	for i, n := range sizes {
		out = append(out,
			llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Name: "read_file", Arguments: map[string]any{"path": "f"}}}},
			llm.Message{Role: llm.RoleTool, ToolName: "read_file", Content: strings.Repeat(string(rune('a'+i)), n)},
		)
	}
	return out
}

func TestCompactLeavesSmallConversationsAlone(t *testing.T) {
	m := msgs(1000, 1000)
	if n := compact(m, nil, 100000); n != 0 {
		t.Fatalf("stubbed %d under budget", n)
	}
}

func TestCompactStubsOldestFirstAndStopsAtBudget(t *testing.T) {
	m := msgs(4000, 4000, 4000, 4000, 4000) // 5 tool results of 4000 bytes
	budget := estimateTokens(m, nil) - 1500 // need to free ~6000 bytes: two results
	n := compact(m, nil, budget)
	if n != 2 {
		t.Fatalf("stubbed %d, want 2 (just enough)", n)
	}
	var tool []llm.Message
	for _, x := range m {
		if x.Role == llm.RoleTool {
			tool = append(tool, x)
		}
	}
	if !isStub(tool[0].Content) || !isStub(tool[1].Content) || isStub(tool[2].Content) {
		t.Fatalf("wrong results stubbed: %v", []bool{isStub(tool[0].Content), isStub(tool[1].Content), isStub(tool[2].Content)})
	}
	if !strings.Contains(tool[0].Content, "4000 bytes") || !strings.Contains(tool[0].Content, "read_file") {
		t.Fatalf("stub should say what was dropped: %q", tool[0].Content)
	}
}

func TestCompactNeverBreaksPairsOrTouchesRecentMessages(t *testing.T) {
	m := msgs(5000, 5000, 5000, 5000)
	before := len(m)
	var roles []llm.Role
	for _, x := range m {
		roles = append(roles, x.Role)
	}
	compact(m, nil, 10) // impossible budget: stub everything allowed
	if len(m) != before {
		t.Fatal("compaction removed messages")
	}
	for i, x := range m {
		if x.Role != roles[i] {
			t.Fatalf("message %d changed role", i)
		}
	}
	// The last keepRecent messages are untouched.
	for _, x := range m[len(m)-keepRecent:] {
		if x.Role == llm.RoleTool && isStub(x.Content) {
			t.Fatal("a recent tool result was stubbed")
		}
	}
	if m[0].Content != "system" || m[1].Content != "task" {
		t.Fatal("system prompt or task was altered")
	}
}

func TestCompactIsIdempotentAndSkipsSmallResults(t *testing.T) {
	m := msgs(5000, 5000, 5000, 5000)
	compact(m, nil, 10)
	snapshot := make([]string, len(m))
	for i, x := range m {
		snapshot[i] = x.Content
	}
	if n := compact(m, nil, 10); n != 0 {
		t.Fatalf("second pass stubbed %d more", n)
	}
	for i, x := range m {
		if x.Content != snapshot[i] {
			t.Fatal("second pass changed content")
		}
	}
	small := msgs(50, 50, 50, 50)
	if n := compact(small, nil, 1); n != 0 {
		t.Fatalf("tiny results are not worth stubbing, got %d", n)
	}
}

func TestCompactShortensOversizedRecentResultsAsALastResort(t *testing.T) {
	m := msgs(30000) // the only result is recent, so it is protected from stubbing
	if n := compact(m, nil, 1000); n != 1 {
		t.Fatalf("changed %d, want 1", n)
	}
	got := m[len(m)-1].Content
	if isStub(got) || !strings.Contains(got, "truncated") || len(got) > recentCap+100 {
		t.Fatalf("recent result should be shortened, not dropped: %d bytes %.80q", len(got), got)
	}
	if !strings.HasPrefix(got, "aaa") || !strings.HasSuffix(got, "aaa") {
		t.Fatal("head and tail should both survive")
	}
	if n := compact(m, nil, 1000); n != 0 {
		t.Fatalf("second pass changed %d more", n)
	}
}

func TestAgentCompactsBeforeTheModelSeesAnOverflow(t *testing.T) {
	big := func(int, types.ToolCall) (types.ToolResult, error) {
		return types.ToolResult{Output: strings.Repeat("x", 4000)}, nil
	}
	steps := []func(llm.Request) (llm.Response, error){}
	for i := 0; i < 5; i++ {
		steps = append(steps, use(call("list_dir", map[string]any{"path": strings.Repeat("d", i+1)})))
	}
	steps = append(steps, say("done"))
	e := newEnv(t, steps...)
	e.hands.exec = big
	e.r.Config.ToolAllowlist = []types.ToolName{types.ToolListDir} // keep tool-def tokens out of the budget math
	e.r.Config.ContextBudget = 2500                                // tokens; five 4000-byte results would be ~5000
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	last := e.provider.requests[len(e.provider.requests)-1]
	stubbed, intact := 0, 0
	for _, m := range last.Messages {
		if m.Role != llm.RoleTool {
			continue
		}
		if isStub(m.Content) {
			stubbed++
		} else {
			intact++
		}
	}
	if stubbed == 0 || intact == 0 {
		t.Fatalf("want old results stubbed and recent ones kept, got stubbed=%d intact=%d", stubbed, intact)
	}
	if est := estimateTokens(last.Messages, last.Tools); est > 2500+400 {
		t.Fatalf("history still ~%d tokens for a 2500 budget", est)
	}
	// The log keeps the full output even though the model's copy was shrunk.
	var full int
	for _, ev := range e.events(t) {
		if ev.Type == types.EventToolResult && strings.Contains(string(ev.Payload), strings.Repeat("x", 4000)) {
			full++
		}
	}
	if full != 5 {
		t.Fatalf("session log should keep all 5 full outputs, kept %d", full)
	}
}

// ---- prompt ----------------------------------------------------------------

// The system prompt carries behavior the loop relies on. These phrases are the
// rules each one exists for; if a wording change drops one, this fails.
func TestSystemPromptKeepsItsRules(t *testing.T) {
	prompt := buildSystemPrompt(offeredFor(t, nil))
	rules := map[string][]string{
		"explore before editing":        {"Look before you change anything"},
		"paths are workspace relative":  {"relative to the workspace root"},
		"verify changes":                {"verify it with shell"},
		"do not loop on failures":       {"Do not repeat a call that already failed"},
		"final answer ends the session": {"no tool calls ends the session"},
		"budget awareness":              {"limited number of steps"},
	}
	for why, alts := range rules {
		ok := false
		for _, a := range alts {
			ok = ok || strings.Contains(prompt, a)
		}
		if !ok {
			t.Errorf("system prompt lost the rule %q (looking for any of %q)", why, alts)
		}
	}
}

func offeredFor(t *testing.T, gw Gateway) []tools.Spec {
	t.Helper()
	r := &Runner{Gateway: gw, Config: defaultConfig()}
	return r.offeredTools()
}

// ---- config ----------------------------------------------------------------

func TestConfigToolPolicyAndBudget(t *testing.T) {
	t.Setenv("AGENT_MODE", "ollama")
	t.Setenv("OLLAMA_NUM_CTX", "10000")
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ContextBudget != 7000 {
		t.Fatalf("default budget = %d, want 70%% of the window", cfg.ContextBudget)
	}

	t.Setenv("AGENT_CONTEXT_BUDGET_TOKENS", "4000")
	t.Setenv("AGENT_READONLY", "true")
	t.Setenv("AGENT_TOOLS", "read_file, grep ,web_search")
	cfg, err = ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ContextBudget != 4000 || !cfg.ReadOnly || len(cfg.ToolAllowlist) != 3 || cfg.ToolAllowlist[1] != "grep" {
		t.Fatalf("cfg = %+v", cfg)
	}

	t.Setenv("AGENT_TOOLS", "read_file,delete_all")
	if _, err := ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "delete_all") {
		t.Fatalf("typo in AGENT_TOOLS not caught: %v", err)
	}

	t.Setenv("AGENT_TOOLS", "")
	t.Setenv("AGENT_CONTEXT_BUDGET_TOKENS", "100")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("a 100-token budget should be rejected")
	}
}

// ---- readiness and drain -------------------------------------------------------

type pingSessions struct {
	memSessions
	err error
}

func (p pingSessions) Ping(context.Context) error { return p.err }

type pingHands struct {
	*fakeHands
	err error
}

func (p pingHands) Ping(context.Context) error { return p.err }

type pingModel struct {
	llm.Provider
	err error
}

func (p pingModel) Ping(context.Context) error { return p.err }

func readyBody(t *testing.T, api *API) (int, string) {
	t.Helper()
	mux := http.NewServeMux()
	api.Mount(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ready", nil))
	return rec.Code, rec.Body.String()
}

func TestReadyReportsDependencies(t *testing.T) {
	e := newEnv(t)
	e.r.Sessions = pingSessions{memSessions{e.store}, nil}
	e.r.Hands = pingHands{e.hands, nil}
	e.r.Provider = pingModel{e.provider, nil}
	e.r.Config.Mode = ModeOllama
	api := &API{Runner: e.r, Log: e.r.Log}

	code, body := readyBody(t, api)
	if code != 200 || !strings.Contains(body, `"status":"ready"`) || !strings.Contains(body, `"model":"ok"`) {
		t.Fatalf("healthy: %d %s", code, body)
	}

	// A missing model is the usual first-run problem; it must be obvious.
	e.r.Provider = pingModel{e.provider, context.DeadlineExceeded}
	code, body = readyBody(t, api)
	if code != 503 || !strings.Contains(body, "not_ready") || !strings.Contains(body, "model") {
		t.Fatalf("model down in ollama mode: %d %s", code, body)
	}

	// In mock mode the model is not needed, so it must not block readiness.
	e.r.Config.Mode = ModeMock
	code, body = readyBody(t, api)
	if code != 200 || !strings.Contains(body, "not needed in mock mode") {
		t.Fatalf("model down in mock mode: %d %s", code, body)
	}

	e.r.Hands = pingHands{e.hands, context.Canceled}
	if code, _ := readyBody(t, api); code != 503 {
		t.Fatalf("dispatch down should make the harness not ready, got %d", code)
	}
}

func TestDrainRefusesNewWakesAndWaitsForRunning(t *testing.T) {
	e := newEnv(t)
	api := &API{Runner: e.r, Log: e.r.Log}
	mux := http.NewServeMux()
	api.Mount(mux)

	wake := func(mode string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/"+e.sessID+"/wake?mode="+mode, nil))
		return rec
	}

	if rec := wake("bogus"); rec.Code != 400 || !strings.Contains(rec.Body.String(), `"code":"bad_request"`) {
		t.Fatalf("bad mode: %d %s", rec.Code, rec.Body.String())
	}
	if rec := wake("mock"); rec.Code != 202 {
		t.Fatalf("wake: %d", rec.Code)
	}
	if !api.Wait(10_000_000_000) {
		t.Fatal("running session did not finish")
	}
	if got := e.session(t).Status; got != types.SessionCompleted {
		t.Fatalf("session status = %s", got)
	}

	api.BeginDrain()
	if rec := wake("mock"); rec.Code != 503 {
		t.Fatalf("a draining harness must refuse new work, got %d", rec.Code)
	}
	if code, body := readyBody(t, api); code != 503 || !strings.Contains(body, `"draining":true`) {
		t.Fatalf("ready while draining: %d %s", code, body)
	}
}
