package harness

import (
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/types"
)

func TestAsyncToolCallContinuesAndDelivers(t *testing.T) {
	started := make(chan struct{})
	e := newEnv(t,
		use(call("web_search", map[string]any{"query": "paris", "async": "true"})),
		say("packing list: passport, charger, toothbrush"),
	)
	gw := gatewayWith(types.ToolWebSearch)
	gw.delay = 80 * time.Millisecond
	gw.onCall = func() { close(started) }
	e.r.Gateway = gw

	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	default:
		t.Fatal("gateway never started")
	}
	var sawPlaceholder, sawDelivery bool
	for _, req := range e.provider.requests {
		for _, m := range req.Messages {
			if m.Role == llm.RoleTool && strings.Contains(m.Content, "status: running") {
				sawPlaceholder = true
			}
		}
	}
	for _, ev := range e.events(t) {
		if ev.Type == types.EventUserMessage && strings.Contains(string(ev.Payload), "[async tool result]") {
			sawDelivery = true
		}
		if ev.Type == types.EventUserMessage && strings.Contains(string(ev.Payload), "gateway answer") {
			sawDelivery = true
		}
	}
	if !sawPlaceholder {
		t.Fatal("expected async placeholder tool result")
	}
	if !sawDelivery {
		t.Fatal("expected async result delivered into the session before finish")
	}
	if len(gw.calls) != 1 {
		t.Fatalf("gateway calls = %d", len(gw.calls))
	}
}
