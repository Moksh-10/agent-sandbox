package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/types"
)

// Live checks against the real services. They cost a little and need network,
// so they only run when you opt in by setting the real keys:
//
//	EXA_API_KEY=... CONTEXT7_API_KEY=... go test ./gateway -run Live -v
func liveGateway(t *testing.T) *Gateway {
	t.Helper()
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, quiet)
}

func TestLiveExaSearch(t *testing.T) {
	cfg, _ := ConfigFromEnv()
	if cfg.ExaKey == "" {
		t.Skip("EXA_API_KEY not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := liveGateway(t).Execute(ctx, types.ToolCall{ID: "live", Name: types.ToolWebSearch,
		Arguments: map[string]string{"query": "Go programming language release notes", "num_results": "3"}})
	if res.Error != "" {
		t.Fatalf("live search failed: %s", res.Error)
	}
	if !strings.Contains(res.Output, "URL: http") {
		t.Fatalf("no results in output:\n%s", res.Output)
	}
	t.Logf("\n%s", res.Output)
}

func TestLiveContext7(t *testing.T) {
	cfg, _ := ConfigFromEnv()
	if cfg.Context7Key == "" {
		t.Skip("CONTEXT7_API_KEY not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	g := liveGateway(t)

	found := g.Execute(ctx, types.ToolCall{ID: "live1", Name: types.ToolResolveLibrary,
		Arguments: map[string]string{"libraryName": "react", "query": "how do I use effects"}})
	if found.Error != "" {
		t.Fatalf("resolve failed: %s", found.Error)
	}
	t.Logf("\n%s", found.Output)

	// Take the first id from the real response and query it.
	var id string
	for _, line := range strings.Split(found.Output, "\n") {
		if strings.HasPrefix(line, "- /") {
			id = strings.TrimPrefix(strings.SplitN(line, ":", 2)[0], "- ")
			break
		}
	}
	if id == "" {
		t.Fatalf("no library id in output:\n%s", found.Output)
	}
	docs := g.Execute(ctx, types.ToolCall{ID: "live2", Name: types.ToolQueryDocs,
		Arguments: map[string]string{"libraryId": id, "query": "how do I use effects"}})
	if docs.Error != "" {
		t.Fatalf("query_docs(%s) failed: %s", id, docs.Error)
	}
	if len(strings.TrimSpace(docs.Output)) < 100 {
		t.Fatalf("suspiciously short documentation:\n%s", docs.Output)
	}
	t.Logf("\n%s", docs.Output[:min(len(docs.Output), 1200)])
}
