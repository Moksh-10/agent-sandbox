package session

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/retry"
	"github.com/Moksh-10/agent-sandbox/types"
)

func newServer(t *testing.T, store *Store, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	(&API{Store: store, Log: quiet}).Mount(mux)
	var h http.Handler = platform.Wrap(platform.Options{Service: "session", Log: quiet, Metrics: platform.NewMetrics(), MaxBodyBytes: 1 << 20}, mux)
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, url string, headers map[string]string, body any) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func TestCreateSessionIdempotencyKey(t *testing.T) {
	store := NewStore()
	srv := newServer(t, store, nil)
	hdr := map[string]string{"Idempotency-Key": "abc-123"}

	r1, b1 := post(t, srv.URL+"/v1/sessions", hdr, map[string]string{"message": "do it"})
	var s1 types.Session
	_ = json.Unmarshal(b1, &s1)
	if r1.StatusCode != 201 || s1.ID == "" || r1.Header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("first: %d %s", r1.StatusCode, b1)
	}
	r2, b2 := post(t, srv.URL+"/v1/sessions", hdr, map[string]string{"message": "do it"})
	var s2 types.Session
	_ = json.Unmarshal(b2, &s2)
	if r2.StatusCode != 200 || s2.ID != s1.ID || r2.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d %s replayed=%q", r2.StatusCode, b2, r2.Header.Get("Idempotent-Replayed"))
	}
	if store.Count() != 1 {
		t.Fatalf("sessions = %d", store.Count())
	}
	if r, _ := post(t, srv.URL+"/v1/sessions", map[string]string{"Idempotency-Key": "bad key!"}, map[string]string{"message": "x"}); r.StatusCode != 400 {
		t.Fatalf("an unsafe key must be rejected, got %d", r.StatusCode)
	}
}

func TestEmitEventKeyOverHTTP(t *testing.T) {
	store := NewStore()
	srv := newServer(t, store, nil)
	sess, _ := store.Create(ctx, "t")
	url := srv.URL + "/v1/sessions/" + sess.ID + "/events"

	r1, _ := post(t, url, nil, map[string]any{"type": "a", "payload": map[string]int{"n": 1}, "key": "k1"})
	r2, _ := post(t, url, nil, map[string]any{"type": "a", "payload": map[string]int{"n": 1}, "key": "k1"})
	if r1.StatusCode != 201 || r2.StatusCode != 200 || r2.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("statuses %d then %d", r1.StatusCode, r2.StatusCode)
	}
	if events, _ := store.GetEvents(ctx, sess.ID, 0, 0); len(events) != 1 {
		t.Fatalf("%d events", len(events))
	}
	if r, _ := post(t, url, nil, map[string]any{"type": "a", "key": "spaces not allowed"}); r.StatusCode != 400 {
		t.Fatalf("bad key: %d", r.StatusCode)
	}
	if r, _ := post(t, srv.URL+"/v1/sessions/ghost/events", nil, map[string]any{"type": "a"}); r.StatusCode != 404 {
		t.Fatalf("unknown session: %d", r.StatusCode)
	}
}

func TestStoreFailureIs500NotNotFound(t *testing.T) {
	dir := t.TempDir()
	store := openDurable(t, dir)
	srv := newServer(t, store, nil)
	sess, _ := store.Create(ctx, "t")
	// Break the disk under the store: appends must now fail loudly.
	store.mu.Lock()
	for _, f := range store.files {
		f.Close()
	}
	store.mu.Unlock()

	r, _ := post(t, srv.URL+"/v1/sessions/"+sess.ID+"/events", nil, map[string]any{"type": "a"})
	if r.StatusCode != 500 {
		t.Fatalf("a failed write must be a 500, got %d", r.StatusCode)
	}
	if events, _ := store.GetEvents(ctx, sess.ID, 0, 0); len(events) != 0 {
		t.Fatal("memory got ahead of disk: an event that was never persisted is visible")
	}
}

// ---- client ----------------------------------------------------------------

func fastRetry() retry.Policy {
	return retry.Policy{MaxAttempts: 4, Base: time.Millisecond, Max: 2 * time.Millisecond,
		Sleep: func(context.Context, time.Duration) error { return nil }}
}

func TestClientRetriesTransientFailures(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode(types.Session{ID: "s1", Status: types.SessionRunning})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Retry: fastRetry()}
	got, err := c.Get(ctx, "s1")
	if err != nil || got.ID != "s1" || calls.Load() != 3 {
		t.Fatalf("got=%+v err=%v calls=%d", got, err, calls.Load())
	}
}

func TestClientDoesNotRetryCallerErrors(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	(&API{Store: NewStore(), Log: quiet}).Mount(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Retry: fastRetry()}
	_, err := c.Get(ctx, "ghost")
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") || calls.Load() != 1 {
		t.Fatalf("a 404 is final: err=%v calls=%d", err, calls.Load())
	}
}

func TestClientGivesUpAfterTheRetryBudget(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Retry: fastRetry()}
	if _, err := c.Get(ctx, "s"); err == nil || calls.Load() != 4 {
		t.Fatalf("err=%v calls=%d, want 4 attempts then an error", err, calls.Load())
	}
}

// The case idempotency exists for: the server stores the event, but the response
// is lost, so the client retries. The log must contain the event exactly once.
func TestLostResponseDoesNotDuplicateAnEvent(t *testing.T) {
	store := NewStore()
	sess, _ := store.Create(ctx, "t")
	var emits atomic.Int32
	srv := newServer(t, store, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events") && emits.Add(1) == 1 {
				next.ServeHTTP(httptest.NewRecorder(), r) // processed and stored...
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close() // ...but the client never hears back
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	c := &Client{BaseURL: srv.URL, Retry: fastRetry()}
	if err := c.Emit(ctx, sess.ID, "tool.result", map[string]string{"out": "x"}); err != nil {
		t.Fatalf("emit should succeed after the retry: %v", err)
	}
	if emits.Load() != 2 {
		t.Fatalf("expected the client to retry once, saw %d attempts", emits.Load())
	}
	events, _ := store.GetEvents(ctx, sess.ID, 0, 0)
	if len(events) != 1 {
		t.Fatalf("the log has %d copies of the event, want exactly 1: %+v", len(events), events)
	}
}

func TestClientPagesThroughALongLog(t *testing.T) {
	store := NewStore()
	sess, _ := store.Create(ctx, "t")
	for range eventsPageSize + 120 {
		_, _ = store.Emit(ctx, sess.ID, "e", nil)
	}
	srv := newServer(t, store, nil)
	c := &Client{BaseURL: srv.URL, Retry: fastRetry()}
	events, err := c.GetEvents(ctx, sess.ID, 0)
	if err != nil || len(events) != eventsPageSize+120 {
		t.Fatalf("got %d events err=%v", len(events), err)
	}
	for i, e := range events {
		if e.Seq != i+1 {
			t.Fatalf("event %d has seq %d: pages overlapped or skipped", i, e.Seq)
		}
	}
}
