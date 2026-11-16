package harness

import (
	"context"
	"log/slog"

	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/types"
)

// lease is a session's claim on one sandbox. It is taken lazily, on the first
// tool call, so a session that never needs a sandbox never pays for one; and it
// can be dropped and re-taken, because a sandbox is disposable.
type lease struct {
	hands     Hands
	sessions  Sessions
	log       *slog.Logger
	sessionID string
	meta      *types.Session

	slot types.SandboxSlot
	held bool
}

func (l *lease) get(ctx context.Context) (types.SandboxSlot, error) {
	if l.held {
		return l.slot, nil
	}
	slot, err := l.hands.Allocate(ctx, l.sessionID)
	if err != nil {
		return types.SandboxSlot{}, err
	}
	l.slot, l.held = slot, true
	l.meta.SandboxID, l.meta.SandboxURL = slot.SandboxID, slot.BaseURL
	_ = l.sessions.PutMeta(ctx, l.sessionID, *l.meta)
	_ = l.sessions.Emit(ctx, l.sessionID, types.EventSandboxProvision, slot)
	l.log.InfoContext(ctx, "sandbox provisioned", "sandbox", slot.SandboxID)
	return slot, nil
}

// lost gives up a sandbox that stopped answering. The next get() provisions a
// fresh one; the model just sees the failed call as a tool error.
func (l *lease) lost(ctx context.Context, reason string) {
	if !l.held {
		return
	}
	l.log.WarnContext(ctx, "sandbox lost", "sandbox", l.slot.SandboxID, "reason", reason)
	platform.DefaultMetrics.Inc("sandboxes_lost_total")
	_ = l.sessions.Emit(ctx, l.sessionID, types.EventSandboxLost, map[string]string{
		"sandbox_id": l.slot.SandboxID, "reason": reason,
	})
	l.release()
}

func (l *lease) release() {
	if !l.held {
		return
	}
	l.hands.Release(context.Background(), l.slot)
	l.held = false
}
