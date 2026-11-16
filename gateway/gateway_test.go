package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/retry"
	"github.com/Moksh-10/agent-sandbox/types"
)

const (
	testExaKey = "exa-secret-key-123"
	testC7Key  = "ctx7sk-secret-key-456"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type sleeps struct{ delays []time.Duration }

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.delays = append(s.delays, d)
	return nil
}

// newGateway points both services at one test server.
func newGateway(t *testing.T, h http.Handler) (*Gateway, *sleeps) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	sl := &sleeps{}
	cfg := Config{
		ExaKey: testExaKey, ExaBase: srv.URL,
		Context7Key: testC7Key, Context7Base: srv.URL,
		MaxConcurrent: 2, Timeout: 5 * time.Second, MaxBytes: 16 << 10, MaxBody: 1 << 20,
		Policy: retry.Policy{MaxAttempts: 3, Base: time.Millisecond, Max: 2 * time.Millisecond, Sleep: sl.sleep},
		HTTP: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	return New(cfg, quiet), sl
}

func run(g *Gateway, name types.ToolName, args map[string]string) types.ToolResult {
	return g.Execute(context.Background(), types.ToolCall{ID: "c1", Name: name, Arguments: args})
}

func TestExaRequestAndFormatting(t *testing.T) {
	var gotBody map[string]any
	var gotKey, gotPath string
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath = r.Header.Get("x-api-key"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"requestId":"r1","results":[
			{"title":"Go 1.23 released","url":"https://go.dev/blog/go1.23","publishedDate":"2024-08-13T00:00:00.000Z",
			 "highlights":["Go 1.23 adds iterators.","Range over func is stable."]},
			{"title":"","url":"https://example.com/x","text":"fallback body text"}]}`))
	}))

	res := run(g, types.ToolWebSearch, map[string]string{"query": "go 1.23 release", "num_results": "50", "include_domains": "go.dev, pkg.go.dev ,"})
	if res.Error != "" {
		t.Fatalf("error: %s", res.Error)
	}

	if gotPath != "/search" || gotKey != testExaKey {
		t.Fatalf("path=%q key header ok=%v", gotPath, gotKey == testExaKey)
	}
	if gotBody["query"] != "go 1.23 release" || gotBody["type"] != "auto" {
		t.Fatalf("body = %v", gotBody)
	}
	if gotBody["numResults"] != float64(10) {
		t.Fatalf("num_results was not clamped to 10: %v", gotBody["numResults"])
	}
	domains, _ := gotBody["includeDomains"].([]any)
	if len(domains) != 2 || domains[0] != "go.dev" || domains[1] != "pkg.go.dev" {
		t.Fatalf("includeDomains = %v", gotBody["includeDomains"])
	}
	// Contents live under "contents" on /search, with an explicit highlight budget.
	hl := gotBody["contents"].(map[string]any)["highlights"].(map[string]any)
	if hl["maxCharacters"] != float64(exaHighlightChars) {
		t.Fatalf("contents = %v", gotBody["contents"])
	}

	for _, want := range []string{"1. Go 1.23 released", "https://go.dev/blog/go1.23", "Published: 2024-08-13", "- Go 1.23 adds iterators.", "2. https://example.com/x", "- fallback body text"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("output missing %q:\n%s", want, res.Output)
		}
	}
}

func TestExaNoResultsIsNotAnError(t *testing.T) {
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	res := run(g, types.ToolWebSearch, map[string]string{"query": "zzzz"})
	if res.Error != "" || !strings.Contains(res.Output, "No results") {
		t.Fatalf("res = %+v", res)
	}
}

func TestErrorMappingAndRetries(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		header    map[string]string
		wantCode  string
		wantCalls int32
	}{
		{"bad credentials are not retried", 401, nil, CodeAuth, 1},
		{"out of credits", 402, nil, CodeQuota, 1},
		{"bad request is not retried", 400, nil, CodeBadRequest, 1},
		{"rate limit is retried then reported", 429, map[string]string{"Retry-After": "1"}, CodeRateLimited, 3},
		{"server errors are retried then reported", 503, nil, CodeUpstream, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				for k, v := range tt.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"error":"upstream detail"}`))
			}))
			res := run(g, types.ToolWebSearch, map[string]string{"query": "x"})
			if !strings.HasPrefix(res.Error, tt.wantCode+":") {
				t.Fatalf("error = %q, want code %s", res.Error, tt.wantCode)
			}
			if calls.Load() != tt.wantCalls {
				t.Fatalf("upstream called %d times, want %d", calls.Load(), tt.wantCalls)
			}
			if strings.Contains(res.Error, testExaKey) {
				t.Fatal("API key leaked into the model-visible error")
			}
		})
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	var calls atomic.Int32
	g, sl := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(429)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"ok","url":"https://x"}]}`))
	}))
	res := run(g, types.ToolWebSearch, map[string]string{"query": "x"})
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	if len(sl.delays) != 1 || sl.delays[0] < 3*time.Second {
		t.Fatalf("delays = %v, want at least the server's 3s", sl.delays)
	}
}

func TestExcessiveRetryAfterIsNotWaitedOut(t *testing.T) {
	var calls atomic.Int32
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(429)
	}))
	res := run(g, types.ToolWebSearch, map[string]string{"query": "x"})
	if !strings.HasPrefix(res.Error, CodeRateLimited+":") || calls.Load() != 1 {
		t.Fatalf("error=%q calls=%d", res.Error, calls.Load())
	}
}

func TestBreakerOpensAfterRepeatedUpstreamFailures(t *testing.T) {
	var calls atomic.Int32
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
	}))
	// Each call makes 3 attempts; the breaker opens after 5 failures.
	run(g, types.ToolWebSearch, map[string]string{"query": "a"})
	run(g, types.ToolWebSearch, map[string]string{"query": "b"})
	before := calls.Load()
	res := run(g, types.ToolWebSearch, map[string]string{"query": "c"})
	if !strings.HasPrefix(res.Error, CodeUnavailable+":") {
		t.Fatalf("error = %q", res.Error)
	}
	if calls.Load() != before {
		t.Fatal("an open breaker still sent a request")
	}
}

func TestPolicyRejectionsDoNotTripTheBreaker(t *testing.T) {
	var calls atomic.Int32
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(400)
	}))
	for range 10 {
		run(g, types.ToolWebSearch, map[string]string{"query": "x"})
	}
	if calls.Load() != 10 {
		t.Fatalf("calls = %d; 4xx responses must not open the breaker", calls.Load())
	}
}

func TestResolveLibrary(t *testing.T) {
	var gotAuth, gotPath string
	var gotQuery map[string][]string
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotQuery = r.Header.Get("Authorization"), r.URL.Path, r.URL.Query()
		_, _ = w.Write([]byte(`{"results":[
			{"id":"/vercel/next.js","title":"Next.js","description":"The React framework"},
			{"id":"/vercel/next.js/v14","title":"Next.js 14","description":""}]}`))
	}))
	res := run(g, types.ToolResolveLibrary, map[string]string{"libraryName": "next.js", "query": "routing"})
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	if gotAuth != "Bearer "+testC7Key || gotPath != "/api/v2/libs/search" {
		t.Fatalf("auth ok=%v path=%q", gotAuth == "Bearer "+testC7Key, gotPath)
	}
	if gotQuery["libraryName"][0] != "next.js" || gotQuery["query"][0] != "routing" {
		t.Fatalf("query = %v", gotQuery)
	}
	if !strings.Contains(res.Output, "/vercel/next.js: Next.js - The React framework") || !strings.Contains(res.Output, "/vercel/next.js/v14") {
		t.Fatalf("output:\n%s", res.Output)
	}
}

func TestQueryDocsRendersSnippets(t *testing.T) {
	var gotQuery map[string][]string
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{
			"infoSnippets":[{"breadcrumb":"Routing > Dynamic","content":"Use brackets in folder names."}],
			"codeSnippets":[{"codeTitle":"Dynamic route","codeDescription":"A [slug] segment.","pageTitle":"Routing",
				"codeList":[{"language":"tsx","code":"export default function Page() {}"}]}]}`))
	}))
	res := run(g, types.ToolQueryDocs, map[string]string{"libraryId": "/vercel/next.js", "query": "dynamic routes"})
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	if gotQuery["libraryId"][0] != "/vercel/next.js" || gotQuery["type"][0] != "json" {
		t.Fatalf("query = %v", gotQuery)
	}
	for _, want := range []string{"## Routing > Dynamic", "Use brackets in folder names.", "### Dynamic route", "```tsx", "export default function Page() {}"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("output missing %q:\n%s", want, res.Output)
		}
	}
}

func TestQueryDocsFallsBackToPlainText(t *testing.T) {
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("# Some docs\nplain markdown body"))
	}))
	res := run(g, types.ToolQueryDocs, map[string]string{"libraryId": "/a/b", "query": "q"})
	if res.Error != "" || !strings.Contains(res.Output, "plain markdown body") {
		t.Fatalf("res = %+v", res)
	}
}

func TestQueryDocsRejectsBadLibraryIDWithoutCallingOut(t *testing.T) {
	var calls atomic.Int32
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1) }))
	for _, id := range []string{"react", "/react", "/a/b/c/d", "/a//b", "/a/b?x=1", "/a/b c"} {
		res := run(g, types.ToolQueryDocs, map[string]string{"libraryId": id, "query": "q"})
		if !strings.HasPrefix(res.Error, CodeBadRequest+":") || !strings.Contains(res.Error, "resolve_library_id") {
			t.Errorf("id %q: error = %q", id, res.Error)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid ids reached the network %d times", calls.Load())
	}
}

func TestQueryDocsStatusHandling(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantCode string
		wantText string
	}{
		{"unknown library", 404, `{}`, CodeNotFound, "resolve_library_id"},
		{"library too large", 422, `{}`, CodeBadRequest, "too large"},
		{"moved library", 301, `{"redirectUrl":"/new/lib"}`, CodeNotFound, "/new/lib"},
		{"bad key", 401, `{}`, CodeAuth, "credentials"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			res := run(g, types.ToolQueryDocs, map[string]string{"libraryId": "/a/b", "query": "q"})
			if !strings.HasPrefix(res.Error, tt.wantCode+":") || !strings.Contains(res.Error, tt.wantText) {
				t.Fatalf("error = %q", res.Error)
			}
			if strings.Contains(res.Error, testC7Key) {
				t.Fatal("key leaked")
			}
		})
	}
}

func TestIndexingIsRetriedThenReported(t *testing.T) {
	var calls atomic.Int32
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(202)
			return
		}
		_, _ = w.Write([]byte(`{"infoSnippets":[{"content":"ready"}]}`))
	}))
	res := run(g, types.ToolQueryDocs, map[string]string{"libraryId": "/a/b", "query": "q"})
	if res.Error != "" || !strings.Contains(res.Output, "ready") {
		t.Fatalf("a library that finishes indexing should succeed: %+v", res)
	}

	always202, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(202) }))
	res = run(always202, types.ToolQueryDocs, map[string]string{"libraryId": "/a/b", "query": "q"})
	if !strings.HasPrefix(res.Error, CodeIndexing+":") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestRedirectsAreNeverFollowed(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
			t.Error("credentials were sent to the redirect target")
		}
	}))
	defer other.Close()
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	res := run(g, types.ToolWebSearch, map[string]string{"query": "x"})
	if res.Error == "" {
		t.Fatal("a redirect should not be treated as success")
	}
	if elsewhere.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestOversizedResponseIsRejected(t *testing.T) {
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 2<<20)))
	}))
	res := run(g, types.ToolWebSearch, map[string]string{"query": "x"})
	if !strings.HasPrefix(res.Error, CodeUpstream+":") || !strings.Contains(res.Error, "large") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestUnreachableUpstreamDoesNotLeakTheQuery(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	cfg := Config{ExaKey: testExaKey, ExaBase: base, MaxConcurrent: 1, Timeout: time.Second, MaxBytes: 1 << 10, MaxBody: 1 << 10,
		Policy: retry.Policy{MaxAttempts: 2, Base: time.Millisecond, Sleep: (&sleeps{}).sleep}}
	g := New(cfg, quiet)
	res := run(g, types.ToolWebSearch, map[string]string{"query": "my private question"})
	if !strings.HasPrefix(res.Error, CodeUpstream+":") {
		t.Fatalf("error = %q", res.Error)
	}
	if strings.Contains(res.Error, "private") || strings.Contains(res.Error, base) {
		t.Fatalf("transport error leaked request details: %q", res.Error)
	}
}

func TestToolsAreOnlyEnabledWithTheirKeys(t *testing.T) {
	none := New(Config{MaxConcurrent: 1}, quiet)
	if len(none.Enabled()) != 0 {
		t.Fatalf("enabled with no keys: %v", none.Enabled())
	}
	exaOnly := New(Config{ExaKey: "k", ExaBase: "http://x", MaxConcurrent: 1}, quiet)
	if got := exaOnly.Enabled(); len(got) != 1 || got[0] != types.ToolWebSearch {
		t.Fatalf("exa only: %v", got)
	}
	c7Only := New(Config{Context7Key: "k", Context7Base: "http://x", MaxConcurrent: 1}, quiet)
	got := c7Only.Enabled()
	if len(got) != 2 || got[0] != types.ToolResolveLibrary || got[1] != types.ToolQueryDocs {
		t.Fatalf("context7 only: %v", got)
	}
	res := none.Execute(context.Background(), types.ToolCall{ID: "c", Name: types.ToolWebSearch, Arguments: map[string]string{"query": "x"}})
	if !strings.Contains(res.Error, "not configured") {
		t.Fatalf("disabled tool error = %q", res.Error)
	}
}

func TestExecuteValidatesArguments(t *testing.T) {
	var calls atomic.Int32
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1) }))
	res := run(g, types.ToolWebSearch, map[string]string{})
	if !strings.Contains(res.Error, `missing required argument "query"`) || calls.Load() != 0 {
		t.Fatalf("error=%q calls=%d", res.Error, calls.Load())
	}
}

func TestOutputIsCapped(t *testing.T) {
	g, _ := newGateway(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"t","url":"https://x","highlights":["` + strings.Repeat("word ", 30000) + `"]}]}`))
	}))
	g.maxBytes = 2048
	res := run(g, types.ToolWebSearch, map[string]string{"query": "x"})
	if len(res.Output) > 2300 {
		t.Fatalf("output is %d bytes, want it capped near 2048", len(res.Output))
	}
}

func TestConfigValidation(t *testing.T) {
	t.Setenv("EXA_API_KEY", "bad key\n")
	if _, err := ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "EXA_API_KEY") {
		t.Fatalf("whitespace in key accepted: %v", err)
	}
	t.Setenv("EXA_API_KEY", "good")
	t.Setenv("EXA_BASE_URL", "ftp://nope")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("bad base url accepted")
	}
	t.Setenv("EXA_BASE_URL", "")
	t.Setenv("GATEWAY_MAX_CONCURRENCY", "0")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("zero concurrency accepted")
	}
	t.Setenv("GATEWAY_MAX_CONCURRENCY", "3")
	cfg, err := ConfigFromEnv()
	if err != nil || cfg.ExaKey != "good" || cfg.MaxConcurrent != 3 || cfg.ExaBase != "https://api.exa.ai" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
}
