package types

import (
	"encoding/json"
	"time"
)

// Event types in the append-only session log.
//
// The log is the source of truth: a harness that crashes can be replaced and
// rebuilds the whole conversation from these events (see harness/history.go).
const (
	EventUserMessage      = "user.message"
	EventAssistantMessage = "assistant.message"
	EventHarnessWake      = "harness.wake"
	EventSandboxProvision = "sandbox.provisioned"
	EventSandboxLost      = "sandbox.lost"
	EventSandboxForked    = "sandbox.forked"
	EventSandboxIdentity  = "sandbox.identity_repaired"
	EventSandboxPortListen = "sandbox.port_listen"
	EventToolCall         = "tool.call"
	EventToolResult       = "tool.result"
	EventTurnCompleted    = "turn.completed"
	EventTaskStarted      = "task.started"
	EventTaskCompleted    = "task.completed"
	EventSessionCompleted = "session.completed"
	EventSessionFailed    = "session.failed"
)

type SessionEvent struct {
	Seq       int             `json:"seq"`
	SessionID string          `json:"session_id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	At        time.Time       `json:"at"`
}

// AssistantMessage is the payload of an EventAssistantMessage: what the model
// said and which tools it asked for in one step.
type AssistantMessage struct {
	Content   string
	ToolCalls []ToolCall
}
