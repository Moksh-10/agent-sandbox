package harness

import (
	"context"
	"sync"

	"github.com/Moksh-10/agent-sandbox/langfuse"
	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

// runMock replays a scripted plan (see mock_plan.go). There is no model: it
// exists to exercise session, dispatch and the sandbox without Ollama.
func (r *Runner) runMock(ctx context.Context, sess types.Session) error {
	turns, total := MockPlan(sess.ID, sess.UserMessage)
	meta := sess
	meta.Status = types.SessionRunning
	meta.TotalTools = total
	meta.Completed = 0
	meta.ErrorMessage = ""
	_ = r.Sessions.PutMeta(ctx, sess.ID, meta)
	_ = r.Sessions.Emit(ctx, sess.ID, types.EventUserMessage, map[string]string{"text": sess.UserMessage})

	ls := &lease{hands: r.Hands, sessions: r.Sessions, log: r.Log, sessionID: sess.ID, meta: &meta}
	defer ls.release()

	for _, turn := range turns {
		slot, err := ls.get(ctx)
		if err != nil {
			return r.fail(sess.ID, err)
		}
		if err := r.mockTurn(ctx, sess.ID, slot.SandboxID, turn); err != nil {
			return r.fail(sess.ID, err)
		}
		meta.Completed += len(turn.Calls)
		_ = r.Sessions.PutMeta(ctx, sess.ID, meta)
		_ = r.Sessions.Emit(ctx, sess.ID, types.EventTurnCompleted, map[string]int{"turn": turn.Index, "tools": len(turn.Calls)})
	}

	meta.Status = types.SessionCompleted
	_ = r.Sessions.PutMeta(ctx, sess.ID, meta)
	_ = r.Sessions.Emit(ctx, sess.ID, types.EventSessionCompleted, map[string]int{"tools": total})
	return nil
}

func (r *Runner) mockTurn(ctx context.Context, sessionID, workerID string, turn types.AgentTurn) error {
	results := make([]types.ToolResult, len(turn.Calls))
	errs := make([]error, len(turn.Calls))
	var wg sync.WaitGroup
	wg.Add(len(turn.Calls))
	for i, call := range turn.Calls {
		go func() {
			defer wg.Done()
			_ = r.Sessions.Emit(ctx, sessionID, types.EventToolCall, call)
			kind := "sandbox"
			if tools.KindOf(call.Name) == tools.KindGateway {
				kind = "gateway"
			}
			tctx, end := r.tracer().StartTool(ctx, langfuse.ToolInfo{
				Name: string(call.Name), CallID: call.ID, Kind: kind, Arguments: call.Arguments,
			})
			results[i], errs[i] = r.Hands.Execute(tctx, workerID, call)
			errMsg := ""
			if results[i].Error != "" {
				errMsg = results[i].Error
			} else if errs[i] != nil {
				errMsg = errs[i].Error()
			}
			end(langfuse.ToolResult{Output: results[i].Output, Error: errMsg})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return err
		}
		_ = r.Sessions.Emit(ctx, sessionID, types.EventToolResult, results[i])
		r.Log.InfoContext(ctx, "tool result", "tool", results[i].Name,
			"ms", results[i].EndedAt.Sub(results[i].StartedAt).Milliseconds())
	}
	return nil
}
