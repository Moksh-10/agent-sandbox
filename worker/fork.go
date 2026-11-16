package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Moksh-10/agent-sandbox/sandbox"
	"github.com/Moksh-10/agent-sandbox/types"
)

// forkState is held on the Poller so a parent can spawn child poll loops after
// a CoW clone (boxd: fork for somebody else's process + every clone wakes confused).
type forkState struct {
	mu       sync.Mutex
	children map[string]context.CancelFunc
}

func (p *Poller) forkSandbox(call types.ToolCall) (output, errMsg string) {
	label := strings.TrimSpace(call.Arguments["label"])
	if label == "" {
		label = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	// Keep the child dir next to the parent workspace, never inside it (would recurse).
	parent := p.Workspace
	childID := "sb-fork-" + label
	childID = sanitizeID(childID)
	childDir := filepath.Join(filepath.Dir(parent), childID)

	if err := sandbox.CloneTree(parent, childDir); err != nil {
		return "", "fork failed: " + err.Error()
	}

	mbox, err := sandbox.NewMailbox(p.Meta.ID, childID)
	if err != nil {
		_ = os.RemoveAll(childDir)
		return "", "fork mailbox: " + err.Error()
	}
	ident, err := sandbox.Repair(mbox)
	if err != nil {
		_ = os.RemoveAll(childDir)
		return "", "identity repair: " + err.Error()
	}

	child := &Poller{
		ControlURL:  p.ControlURL,
		Token:       p.Token,
		Workspace:   childDir,
		Concurrency: p.Concurrency,
		Log:         p.Log,
		HTTP:        p.HTTP,
		DummyEnv:    p.DummyEnv,
		Identity:    &ident,
		Meta: types.SandboxWorker{
			ID:           childID,
			Capabilities: Capabilities(),
			ParentID:     p.Meta.ID,
			Workspace:    childDir,
			Labels: map[string]string{
				"hostname":  ident.Hostname,
				"parent_id": p.Meta.ID,
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.forks.mu.Lock()
	if p.forks.children == nil {
		p.forks.children = map[string]context.CancelFunc{}
	}
	p.forks.children[childID] = cancel
	p.forks.mu.Unlock()

	go func() {
		p.Log.Info("forked child worker starting", "child", childID, "parent", p.Meta.ID, "workspace", childDir)
		child.Run(ctx)
		p.Log.Info("forked child worker stopped", "child", childID)
	}()

	// Tell dispatch about the parent→child relationship (ports / allocate).
	_ = reportFork(context.Background(), p.ControlURL, p.Token, p.Meta.ID, childID, childDir, mbox)

	return fmt.Sprintf(
		"forked sandbox %s from %s\nworkspace: %s\nhostname: %s\nidentity repaired at %s\n"+
			"entropy reseeded (%d bytes mixed)\nchild is polling dispatch as its own worker id",
		childID, p.Meta.ID, childDir, ident.Hostname, ident.At.Format(time.RFC3339), len(ident.Seed),
	), ""
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := b.String()
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}
