package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Moksh-10/agent-sandbox/sandbox"
)

// reportListens observes listening TCP ports from outside the model-run
// command (the host snitches; the guest is not asked). See
// https://boxd.sh/blog/my-kernel-snitches/
func (p *Poller) reportListens() {
	listens, err := sandbox.ObserveListens()
	if err != nil || len(listens) == 0 {
		return
	}
	for i := range listens {
		listens[i].SandboxID = p.Meta.ID
		trig := sandbox.Trigger{
			Code: sandbox.TriggerListenAfter,
			Port: listens[i].Port,
		}
		_ = trig // shape kept for parity with the 8-byte PIO trigger
	}
	body, err := json.Marshal(map[string]any{"listens": listens})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.ControlURL+"/internal/workers/"+p.Meta.ID+"/signals", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	p.auth(req)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

func reportFork(ctx context.Context, controlURL, token, parentID, childID, workspace string, mbox sandbox.ForkMailbox) error {
	body, err := json.Marshal(map[string]any{
		"parent_id": parentID,
		"child_id":  childID,
		"workspace": workspace,
		"mailbox":   mbox,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, controlURL+"/internal/sandboxes/forked", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}
