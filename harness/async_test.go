package harness

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/types"
)

func TestAsyncJobsStartAndAwait(t *testing.T) {
	jobs := newAsyncJobs()
	call := types.ToolCall{ID: "c1", Name: types.ToolWebSearch, Arguments: map[string]string{"query": "x"}}
	started := jobs.start(call, func() types.ToolResult {
		time.Sleep(30 * time.Millisecond)
		return types.ToolResult{CallID: "c1", Name: types.ToolWebSearch, Output: "sunny"}
	})
	if !isAsyncPlaceholder(started) {
		t.Fatalf("want placeholder, got %#v", started)
	}
	if jobs.runningCount() != 1 {
		t.Fatalf("running=%d", jobs.runningCount())
	}

	got, err := jobs.await(context.Background(), nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Output != "sunny" {
		t.Fatalf("await = %#v", got)
	}
	if jobs.runningCount() != 0 {
		t.Fatal("still running")
	}
	// Second await should not redeliver.
	again, err := jobs.await(context.Background(), []string{"c1"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 1 || again[0].Output != "sunny" {
		t.Fatalf("await again = %#v", again)
	}
	if ready := jobs.takeReady(); len(ready) != 0 {
		t.Fatalf("takeReady after await should be empty: %#v", ready)
	}
}

func TestAsyncJobsTakeReady(t *testing.T) {
	jobs := newAsyncJobs()
	_ = jobs.start(types.ToolCall{ID: "a", Name: types.ToolShell}, func() types.ToolResult {
		return types.ToolResult{CallID: "a", Name: types.ToolShell, Output: "ok"}
	})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if ready := jobs.takeReady(); len(ready) == 1 {
			if ready[0].Output != "ok" {
				t.Fatalf("%#v", ready)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for takeReady")
}

func TestAsyncList(t *testing.T) {
	jobs := newAsyncJobs()
	_ = jobs.start(types.ToolCall{ID: "x", Name: types.ToolWebSearch}, func() types.ToolResult {
		return types.ToolResult{CallID: "x", Output: "1"}
	})
	s := jobs.list()
	if !strings.Contains(s, "x") || !strings.Contains(s, "web_search") {
		t.Fatal(s)
	}
}
