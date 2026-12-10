package cloudagent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/types"
	"github.com/google/uuid"
)

func TestDockerShellExecutesTemporaryPrograms(t *testing.T) {
	image := os.Getenv("CLOUD_AGENT_TEST_IMAGE")
	if image == "" {
		t.Skip("set CLOUD_AGENT_TEST_IMAGE to a built sandbox image")
	}
	sandbox := Docker{Image: image}
	id := uuid.NewString()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		output, err := dockerOutput(ctx, "volume", "rm", workspaceVolume(id))
		if err != nil && !strings.Contains(string(output), "no such volume") {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sandbox.Prepare(ctx, id, "", "", false); err != nil {
		t.Fatal(err)
	}
	result, err := sandbox.Execute(ctx, id, types.ToolCall{
		Name: types.ToolShell,
		Arguments: map[string]string{"command": `set -eu
program="$(mktemp /tmp/cloud-test.XXXXXX)"
printf '#!/bin/sh\nprintf "ready"\n' > "$program"
chmod +x "$program"
"$program"`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Error != "" || result.Output != "ready" {
		t.Fatalf("executing a generated program in /tmp: %+v", result)
	}
}
