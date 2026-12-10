// cloud-tool runs inside the workspace container and handles one request.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/Moksh-10/agent-sandbox/cloudagent"
	"github.com/Moksh-10/agent-sandbox/types"
	"github.com/Moksh-10/agent-sandbox/worker"
)

func main() {
	var call types.ToolCall
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 1<<20)).Decode(&call); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	output, message := worker.RunTool("/workspace/project", call)
	result := cloudagent.ToolResult{Output: output, Error: message}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
