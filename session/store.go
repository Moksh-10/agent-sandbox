package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Moksh-10/agent-sandbox/types"
)

// sessionSeq disambiguates IDs when two creates share a UnixNano tick.
var sessionSeq atomic.Uint64

// Store holds sessions and their append-only event logs.
//
// With no directory it lives in memory (tests, quick experiments). With one
// (OpenStore) every change is appended to a per-session file before it becomes
// visible, so a crash or restart loses nothing that was acknowledged.
//
// Two operations are idempotent so callers can retry safely after a timeout:
// creating a session with an idempotency key, and appending an event with an
// event key. Repeating either returns the original instead of making a copy.
type Store struct {
	mu         sync.RWMutex
	meta       map[string]types.Session
	events     map[string][]types.SessionEvent
	eventKeys  map[string]map[string]int // session id -> event key -> seq
	createKeys map[string]string         // idempotency key -> session id

	dir   string
	fsync bool
	files map[string]*os.File
	log   *slog.Logger
}

// NewStore returns an in-memory store.
func NewStore() *Store {
	return &Store{
		meta:       make(map[string]types.Session),
		events:     make(map[string][]types.SessionEvent),
		eventKeys:  make(map[string]map[string]int),
		createKeys: make(map[string]string),
		files:      make(map[string]*os.File),
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// ErrNotFound is returned for an unknown session id.
var ErrNotFound = errors.New("session not found")

func notFound(id string) error { return fmt.Errorf("%w: %s", ErrNotFound, id) }

// ---- durability ------------------------------------------------------------

// record is one line in a session file.
type record struct {
	T       string              `json:"t"` // "meta" or "event"
	Session *types.Session      `json:"session,omitempty"`
	Key     string              `json:"key,omitempty"` // create idempotency key (meta) or event key (event)
	Event   *types.SessionEvent `json:"event,omitempty"`
}

var sessionFile = regexp.MustCompile(`^sess_[0-9]+(_[0-9]+)?\.jsonl$`)

// OpenStore opens (or creates) a durable store in dir and loads what is there.
// fsync makes every write wait for the disk: slower, but an acknowledged write
// survives power loss, not only a process crash.
func OpenStore(dir string, fsync bool, log *slog.Logger) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("session data dir: %w", err)
	}
	s := NewStore()
	s.dir, s.fsync = dir, fsync
	if log != nil {
		s.log = log
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !sessionFile.MatchString(e.Name()) {
			continue
		}
		if err := s.load(filepath.Join(dir, e.Name())); err != nil {
			return nil, fmt.Errorf("loading %s: %w", e.Name(), err)
		}
	}
	s.log.Info("session store opened", "dir", dir, "sessions", len(s.meta), "fsync", fsync)
	return s, nil
}

// load replays one session file. A torn final line (the process died mid-write)
// is cut off so later appends start on a clean line; damage anywhere else is an
// error, because silently skipping the middle of a log would corrupt resumes.
func (s *Store) load(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 1<<20)
	var offset, goodOffset int64
	line := 0
	for {
		raw, readErr := r.ReadBytes('\n')
		if len(raw) > 0 {
			line++
			offset += int64(len(raw))
			complete := bytes.HasSuffix(raw, []byte("\n"))
			var rec record
			if err := json.Unmarshal(bytes.TrimSpace(raw), &rec); err != nil || !complete {
				if readErr == io.EOF {
					s.log.Warn("discarding torn final record", "file", filepath.Base(path), "line", line)
					return os.Truncate(path, goodOffset)
				}
				return fmt.Errorf("line %d is corrupt: %v", line, err)
			}
			s.apply(rec)
			goodOffset = offset
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (s *Store) apply(rec record) {
	switch rec.T {
	case "meta":
		if rec.Session == nil {
			return
		}
		id := rec.Session.ID
		if _, seen := s.meta[id]; !seen {
			s.events[id] = nil
		}
		s.meta[id] = *rec.Session
		if rec.Key != "" {
			s.createKeys[rec.Key] = id
		}
	case "event":
		if rec.Event == nil {
			return
		}
		id := rec.Event.SessionID
		s.events[id] = append(s.events[id], *rec.Event)
		if rec.Key != "" {
			if s.eventKeys[id] == nil {
				s.eventKeys[id] = map[string]int{}
			}
			s.eventKeys[id][rec.Key] = rec.Event.Seq
		}
	}
}

// persist appends one record. It must succeed before the change is applied in
// memory, so memory is never ahead of disk.
func (s *Store) persist(id string, rec record) error {
	if s.dir == "" {
		return nil
	}
	f := s.files[id]
	if f == nil {
		var err error
		f, err = os.OpenFile(filepath.Join(s.dir, id+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
		if err != nil {
			return fmt.Errorf("opening session file: %w", err)
		}
		s.files[id] = f
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	var size int64 = -1
	if fi, err := f.Stat(); err == nil {
		size = fi.Size()
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		// A partial line left behind would corrupt the next record appended
		// after it; cut the file back to where it was.
		if size >= 0 {
			_ = f.Truncate(size)
		}
		return fmt.Errorf("writing session file: %w", err)
	}
	if s.fsync {
		if err := f.Sync(); err != nil {
			return fmt.Errorf("syncing session file: %w", err)
		}
	}
	return nil
}

// Close flushes and closes the session files.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	for id, f := range s.files {
		if err := f.Close(); err != nil && first == nil {
			first = err
		}
		delete(s.files, id)
	}
	return first
}

// ---- sessions --------------------------------------------------------------

func (s *Store) Create(ctx context.Context, userMessage string) (types.Session, error) {
	sess, _, err := s.CreateWithKey(ctx, userMessage, "")
	return sess, err
}

// CreateWithKey creates a session, or, if key was used before, returns that
// session unchanged and reports created=false.
func (s *Store) CreateWithKey(_ context.Context, userMessage, key string) (sess types.Session, created bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key != "" {
		if id, ok := s.createKeys[key]; ok {
			return s.meta[id], false, nil
		}
	}
	sess = types.Session{
		// Nano alone can collide when two creates land in the same tick.
		ID:          fmt.Sprintf("sess_%d_%d", time.Now().UnixNano(), sessionSeq.Add(1)),
		UserMessage: userMessage,
		Status:      types.SessionPending,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	if err := s.persist(sess.ID, record{T: "meta", Session: &sess, Key: key}); err != nil {
		return types.Session{}, false, err
	}
	s.meta[sess.ID] = sess
	s.events[sess.ID] = nil
	if key != "" {
		s.createKeys[key] = sess.ID
	}
	return sess, true, nil
}

func (s *Store) Get(_ context.Context, id string) (types.Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.meta[id]
	if !ok {
		return types.Session{}, notFound(id)
	}
	return sess, nil
}

func (s *Store) Patch(_ context.Context, id string, fn func(*types.Session)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.meta[id]
	if !ok {
		return notFound(id)
	}
	fn(&sess)
	sess.UpdatedAt = time.Now()
	if err := s.persist(id, record{T: "meta", Session: &sess}); err != nil {
		return err
	}
	s.meta[id] = sess
	return nil
}

// ---- events ----------------------------------------------------------------

func (s *Store) Emit(ctx context.Context, id string, eventType string, payload any) (types.SessionEvent, error) {
	ev, _, err := s.EmitWithKey(ctx, id, eventType, payload, "")
	return ev, err
}

// EmitWithKey appends an event. If key was already used for this session the
// original event is returned and duplicate=true, nothing is appended: a caller
// that timed out can resend with the same key without double-writing history.
func (s *Store) EmitWithKey(_ context.Context, id, eventType string, payload any, key string) (ev types.SessionEvent, duplicate bool, err error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return types.SessionEvent{}, false, err
		}
		raw = b
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.meta[id]; !ok {
		return types.SessionEvent{}, false, notFound(id)
	}
	if key != "" {
		if seq, ok := s.eventKeys[id][key]; ok {
			return s.events[id][seq-1], true, nil
		}
	}
	ev = types.SessionEvent{
		Seq: len(s.events[id]) + 1, SessionID: id, Type: eventType, Payload: raw, At: time.Now(),
	}
	if err := s.persist(id, record{T: "event", Event: &ev, Key: key}); err != nil {
		return types.SessionEvent{}, false, err
	}
	s.events[id] = append(s.events[id], ev)
	if key != "" {
		if s.eventKeys[id] == nil {
			s.eventKeys[id] = map[string]int{}
		}
		s.eventKeys[id][key] = ev.Seq
	}
	return ev, false, nil
}

// GetEvents returns events with seq > after (positional slice API).
func (s *Store) GetEvents(_ context.Context, id string, after, limit int) ([]types.SessionEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.meta[id]; !ok {
		return nil, notFound(id)
	}
	var out []types.SessionEvent
	for _, e := range s.events[id] {
		if e.Seq <= after {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Count reports how many sessions the store holds.
func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.meta)
}
