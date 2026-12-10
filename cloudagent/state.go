package cloudagent

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Moksh-10/agent-sandbox/llm"
)

const (
	running     = "running"
	completed   = "completed"
	failed      = "failed"
	canceled    = "canceled"
	interrupted = "interrupted"
)

// Session retains the complete transcript. CompactedThrough only affects the
// context sent to the model. PendingTool is set before dispatching a tool.
type Session struct {
	ID               string        `json:"id"`
	Repository       string        `json:"repository,omitempty"`
	BaseCommit       string        `json:"base_commit,omitempty"`
	Status           string        `json:"status"`
	Error            string        `json:"error,omitempty"`
	Phase            string        `json:"phase,omitempty"`
	ActiveTool       string        `json:"active_tool,omitempty"`
	UpdatedAt        *time.Time    `json:"updated_at,omitempty"`
	WorkspaceReady   bool          `json:"workspace_ready"`
	Messages         []llm.Message `json:"messages"`
	Summary          string        `json:"summary,omitempty"`
	CompactedThrough int           `json:"compacted_through,omitempty"`
	PendingTool      bool          `json:"pending_tool,omitempty"`
	CacheReadTokens  int           `json:"cache_read_tokens"`
	CacheWriteTokens int           `json:"cache_write_tokens"`
}

type store struct{ root string }

func (s store) load(id string) (Session, error) {
	raw, err := os.ReadFile(filepath.Join(s.root, id+".json"))
	if err != nil {
		return Session{}, err
	}
	var session Session
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	err = decoder.Decode(&session)
	return session, err
}

func (s store) save(session *Session) error {
	now := time.Now().UTC()
	session.UpdatedAt = &now
	file, err := os.CreateTemp(s.root, ".session-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := json.NewEncoder(file).Encode(session); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(s.root, session.ID+".json")); err != nil {
		return err
	}
	dir, err := os.Open(s.root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (s store) lock() (*os.File, error) {
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(s.root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}
