// Package worker is the hands: it runs inside the sandbox, polls dispatch for
// tool calls, executes them against the workspace, and posts results back.
// There is no agent loop here and no inbound port.
package worker
