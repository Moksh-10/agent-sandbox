package types

import "time"

// SandboxWorker is a sandbox daemon reachable at BaseURL (worker on some host).
type SandboxWorker struct {
	ID            string
	BaseURL       string
	Capabilities  []ToolName
	LastHeartbeat time.Time
	RegisteredAt  time.Time
	Labels        map[string]string
	// ParentID is set when this worker is a CoW fork of another (boxd-style).
	ParentID string
	// Workspace is the on-box path the worker executes tools against.
	Workspace string
}

// SandboxSlot is one session's lease on a sandbox (id + url for this run).
type SandboxSlot struct {
	SandboxID string
	BaseURL   string
	SessionID string
	Allocated time.Time
	ParentID  string // non-empty when this slot was forked
	Workspace string
}
