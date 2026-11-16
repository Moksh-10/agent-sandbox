package session

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Moksh-10/agent-sandbox/types"
)

var ctx = context.Background()

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func openDurable(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := OpenStore(dir, true, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestCreateWithKeyIsIdempotent(t *testing.T) {
	s := NewStore()
	a, created, err := s.CreateWithKey(ctx, "task", "key-1")
	if err != nil || !created {
		t.Fatalf("first create: created=%v err=%v", created, err)
	}
	b, created, err := s.CreateWithKey(ctx, "a different message", "key-1")
	if err != nil || created || b.ID != a.ID || b.UserMessage != "task" {
		t.Fatalf("replay returned %+v created=%v err=%v; want the original session", b, created, err)
	}
	if s.Count() != 1 {
		t.Fatalf("replay made a second session: %d", s.Count())
	}
	c, created, _ := s.CreateWithKey(ctx, "task", "key-2")
	if !created || c.ID == a.ID {
		t.Fatal("a different key must create a new session")
	}
	d, created, _ := s.CreateWithKey(ctx, "task", "")
	if !created || d.ID == a.ID || d.ID == c.ID {
		t.Fatal("no key means no deduplication")
	}
}

func TestEmitWithKeyIsIdempotent(t *testing.T) {
	s := NewStore()
	sess, _ := s.Create(ctx, "t")

	first, dup, err := s.EmitWithKey(ctx, sess.ID, "tool.result", map[string]int{"n": 1}, "k1")
	if err != nil || dup || first.Seq != 1 {
		t.Fatalf("first: %+v dup=%v err=%v", first, dup, err)
	}
	again, dup, err := s.EmitWithKey(ctx, sess.ID, "tool.result", map[string]int{"n": 999}, "k1")
	if err != nil || !dup || again.Seq != 1 || !strings.Contains(string(again.Payload), `"n":1`) {
		t.Fatalf("replay must return the original event: %+v dup=%v err=%v", again, dup, err)
	}
	if _, dup, _ := s.EmitWithKey(ctx, sess.ID, "x", nil, "k2"); dup {
		t.Fatal("a new key is not a duplicate")
	}
	if _, dup, _ := s.EmitWithKey(ctx, sess.ID, "x", nil, ""); dup {
		t.Fatal("events without a key are never deduplicated")
	}
	events, _ := s.GetEvents(ctx, sess.ID, 0, 0)
	if len(events) != 3 {
		t.Fatalf("log has %d events, want 3 (the replay added none)", len(events))
	}
	// Keys are scoped to a session.
	other, _ := s.Create(ctx, "o")
	if _, dup, _ := s.EmitWithKey(ctx, other.ID, "x", nil, "k1"); dup {
		t.Fatal("a key from another session must not dedupe here")
	}
}

func TestMissingSessionIsNotFound(t *testing.T) {
	s := NewStore()
	if _, err := s.Get(ctx, "nope"); err == nil || !isNotFound(err) {
		t.Fatalf("get: %v", err)
	}
	if _, err := s.Emit(ctx, "nope", "x", nil); !isNotFound(err) {
		t.Fatalf("emit: %v", err)
	}
	if err := s.Patch(ctx, "nope", func(*types.Session) {}); !isNotFound(err) {
		t.Fatalf("patch: %v", err)
	}
}

func isNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "session not found")
}

func TestDurableStoreSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	s := openDurable(t, dir)
	sess, _, _ := s.CreateWithKey(ctx, "build it", "create-key")
	_, _, _ = s.EmitWithKey(ctx, sess.ID, "user.message", map[string]string{"text": "hi"}, "ev-1")
	_, _ = s.Emit(ctx, sess.ID, "assistant.message", map[string]string{"c": "ok"})
	_ = s.Patch(ctx, sess.ID, func(x *types.Session) { x.Status = types.SessionRunning; x.Completed = 4 })
	s.Close()

	re := openDurable(t, dir)
	got, err := re.Get(ctx, sess.ID)
	if err != nil || got.UserMessage != "build it" || got.Status != types.SessionRunning || got.Completed != 4 {
		t.Fatalf("session after restart: %+v err=%v", got, err)
	}
	events, _ := re.GetEvents(ctx, sess.ID, 0, 0)
	if len(events) != 2 || events[0].Seq != 1 || events[1].Seq != 2 || events[1].Type != "assistant.message" {
		t.Fatalf("events after restart: %+v", events)
	}
	// Idempotency survives the restart too: a client retrying across a restart
	// must still not create duplicates.
	again, created, _ := re.CreateWithKey(ctx, "build it", "create-key")
	if created || again.ID != sess.ID {
		t.Fatal("create key was forgotten across a restart")
	}
	if _, dup, _ := re.EmitWithKey(ctx, sess.ID, "user.message", nil, "ev-1"); !dup {
		t.Fatal("event key was forgotten across a restart")
	}
	// New writes continue the sequence.
	ev, _ := re.Emit(ctx, sess.ID, "next", nil)
	if ev.Seq != 3 {
		t.Fatalf("seq after restart = %d, want 3", ev.Seq)
	}
}

func TestTornFinalRecordIsDroppedAndAppendsStayClean(t *testing.T) {
	dir := t.TempDir()
	s := openDurable(t, dir)
	sess, _ := s.Create(ctx, "t")
	_, _ = s.Emit(ctx, sess.ID, "a", nil)
	s.Close()

	// Simulate a crash in the middle of writing the next record.
	path := filepath.Join(dir, sess.ID+".jsonl")
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"t":"event","event":{"seq":2,"session_id":"` + sess.ID + `","type":"b"`)
	f.Close()

	re := openDurable(t, dir)
	events, _ := re.GetEvents(ctx, sess.ID, 0, 0)
	if len(events) != 1 {
		t.Fatalf("the torn record must not appear: %+v", events)
	}
	// The next append must start on a clean line and survive another reload.
	if ev, _ := re.Emit(ctx, sess.ID, "c", nil); ev.Seq != 2 {
		t.Fatalf("seq = %d", ev.Seq)
	}
	re.Close()
	again := openDurable(t, dir)
	events, _ = again.GetEvents(ctx, sess.ID, 0, 0)
	if len(events) != 2 || events[1].Type != "c" {
		t.Fatalf("append after recovery was corrupted: %+v", events)
	}
}

func TestCorruptionInTheMiddleRefusesToStart(t *testing.T) {
	dir := t.TempDir()
	s := openDurable(t, dir)
	sess, _ := s.Create(ctx, "t")
	_, _ = s.Emit(ctx, sess.ID, "a", nil)
	_, _ = s.Emit(ctx, sess.ID, "b", nil)
	s.Close()

	path := filepath.Join(dir, sess.ID+".jsonl")
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	lines[1] = "this is not json"
	_ = os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o640)

	if _, err := OpenStore(dir, true, quiet); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("a damaged middle must stop startup, not silently skip history: %v", err)
	}
}

func TestOpenStoreIgnoresForeignFilesAndCreatesTheDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")
	s, err := OpenStore(dir, false, quiet)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	_ = os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hello"), 0o640)
	_ = os.WriteFile(filepath.Join(dir, "../escape.jsonl"), []byte("{}"), 0o640)
	if re, err := OpenStore(dir, false, quiet); err != nil || re.Count() != 0 {
		t.Fatalf("foreign files should be ignored: count=%d err=%v", re.Count(), err)
	}
}

func TestMemoryStoreNeedsNoDisk(t *testing.T) {
	s := NewStore()
	sess, _ := s.Create(ctx, "t")
	if _, err := s.Emit(ctx, sess.ID, "a", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
