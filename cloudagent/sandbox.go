package cloudagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/Moksh-10/agent-sandbox/types"
)

type ToolResult struct {
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

type Sandbox interface {
	Prepare(ctx context.Context, id, repository, baseCommit string, ready bool) error
	Execute(ctx context.Context, id string, call types.ToolCall) (ToolResult, error)
	Archive(ctx context.Context, id string, out io.Writer) error
}

type Docker struct {
	Image string
}

func (d Docker) Ping(ctx context.Context) error {
	_, err := dockerOutput(ctx, "image", "inspect", "--format", "{{.Id}}", d.Image)
	return err
}

func (d Docker) Prepare(ctx context.Context, id, repository, baseCommit string, ready bool) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if ready {
		if err := removeContainer(ctx, "cloud-agent-"+id); err != nil {
			return err
		}
		_, err := dockerOutput(ctx, "volume", "inspect", workspaceVolume(id))
		return err
	}

	network := "none"
	if repository != "" {
		network = "bridge"
	}
	// A restart can leave a partial clone. Publish it by rename only after it
	// succeeds, and use the completed checkout if the checkpoint was interrupted.
	const initialize = `
set -eu
if [ -d /workspace/project ]; then exit 0; fi
rm -rf /workspace/.checkout
if [ -n "$2" ]; then
  git init -q /workspace/.checkout
  git -C /workspace/.checkout remote add origin "$1"
  GIT_TERMINAL_PROMPT=0 git -C /workspace/.checkout -c credential.helper= fetch --depth 1 --no-tags origin "$2"
  git -C /workspace/.checkout checkout -q --detach FETCH_HEAD
  [ "$(git -C /workspace/.checkout rev-parse HEAD)" = "$2" ]
elif [ -n "$1" ]; then
  GIT_TERMINAL_PROMPT=0 git -c credential.helper= clone --depth 1 --no-tags -- "$1" /workspace/.checkout
else
  mkdir /workspace/.checkout
  git init -q /workspace/.checkout
fi
mv /workspace/.checkout /workspace/project
`
	return d.run(ctx, id, network, false, nil, io.Discard,
		"sh", "-c", initialize, "initialize", repository, baseCommit)
}

func (d Docker) Execute(ctx context.Context, id string, call types.ToolCall) (ToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 135*time.Second)
	defer cancel()
	input, err := json.Marshal(call)
	if err != nil {
		return ToolResult{}, err
	}
	var output bytes.Buffer
	if err := d.run(ctx, id, "none", false, bytes.NewReader(input), &output, "/usr/local/bin/cloud-tool"); err != nil {
		return ToolResult{}, err
	}
	var result ToolResult
	err = json.Unmarshal(output.Bytes(), &result)
	return result, err
}

func (d Docker) Archive(ctx context.Context, id string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if _, err := dockerOutput(ctx, "volume", "inspect", workspaceVolume(id)); err != nil {
		return err
	}
	return d.run(ctx, id, "none", true, nil, out, "tar", "-czf", "-", "-C", "/workspace/project", ".")
}

func (d Docker) run(ctx context.Context, id, network string, readonly bool, in io.Reader, out io.Writer, command ...string) error {
	name := "cloud-agent-" + id
	if err := removeContainer(ctx, name); err != nil {
		return err
	}
	mount := "type=volume,source=" + workspaceVolume(id) + ",target=/workspace"
	if readonly {
		mount += ",readonly"
	}
	// Compilers execute generated test binaries from the temporary directory.
	args := []string{"run", "--rm", "--interactive", "--init", "--name", name,
		"--pull=never", "--network", network, "--read-only", "--user=10001:10001", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--pids-limit=256", "--memory=1g", "--cpus=2",
		"--log-driver=none", "--tmpfs=/tmp:rw,exec,nosuid,nodev,size=512m", "--mount", mount, d.Image}
	cmd := exec.CommandContext(ctx, "docker", append(args, command...)...)
	var diagnostic bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, &diagnostic
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Run(); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if cleanErr := removeContainer(cleanup, name); cleanErr != nil {
			return fmt.Errorf("docker run: %w: %s; cleanup: %v", err, strings.TrimSpace(diagnostic.String()), cleanErr)
		}
		return fmt.Errorf("docker run: %w: %s", err, strings.TrimSpace(diagnostic.String()))
	}
	return nil
}

func workspaceVolume(id string) string { return "cloud-agent-workspace-" + id }

func removeContainer(ctx context.Context, name string) error {
	output, err := dockerOutput(ctx, "container", "rm", "--force", name)
	if strings.Contains(string(output), "No such container") {
		return nil
	}
	return err
}

func dockerOutput(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = 3 * time.Second
	output, err := cmd.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}
