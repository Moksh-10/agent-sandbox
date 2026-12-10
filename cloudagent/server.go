package cloudagent

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/google/uuid"
)

type activity uint8

const (
	agentRun activity = iota + 1
	workspaceExport
)

type operation struct {
	kind   activity
	cancel context.CancelCauseFunc
}

var errCanceledByUser = errors.New("turn canceled by user")

var repositoryURL = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

var baseCommitSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

type Server struct {
	agent   agent
	lock    *os.File
	ctx     context.Context
	cancel  context.CancelFunc
	token   [32]byte
	mu      sync.Mutex
	active  map[string]operation
	workers sync.WaitGroup
}

func NewServer(dir, token string, model llm.Provider, sandbox Sandbox) (*Server, error) {
	if token == "" {
		return nil, errors.New("a server token is required")
	}
	state := store{root: dir}
	lock, err := state.lock()
	if err != nil {
		return nil, fmt.Errorf("lock session directory: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		agent: agent{model: model, sandbox: sandbox, store: state},
		lock:  lock, ctx: ctx, cancel: cancel, token: sha256.Sum256([]byte(token)),
		active: make(map[string]operation),
	}, nil
}

func (s *Server) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.workers.Wait()
	return s.lock.Close()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("POST /v1/sessions", s.create)
	mux.HandleFunc("GET /v1/sessions/{id}", s.get)
	mux.HandleFunc("POST /v1/sessions/{id}/messages", s.followup)
	mux.HandleFunc("POST /v1/sessions/{id}/resume", s.resume)
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", s.cancelTurn)
	mux.HandleFunc("GET /v1/sessions/{id}/workspace", s.archive)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			digest := sha256.Sum256([]byte(token))
			if !ok || subtle.ConstantTimeCompare(digest[:], s.token[:]) != 1 {
				problem(w, http.StatusUnauthorized, "valid bearer token required")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// Providers with a cheap readiness check can report it without generating text.
func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	for _, dependency := range []any{s.agent.sandbox, s.agent.model} {
		if checker, ok := dependency.(interface{ Ping(context.Context) error }); ok {
			if err := checker.Ping(ctx); err != nil {
				problem(w, http.StatusServiceUnavailable, err.Error())
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type request struct {
	Prompt     string `json:"prompt"`
	Repository string `json:"repository,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	input, err := readPrompt(w, r)
	if err != nil {
		problem(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(input.Repository) > 256 || input.Repository != "" && !repositoryURL.MatchString(input.Repository) {
		problem(w, http.StatusBadRequest, "repository must be a public GitHub HTTPS URL")
		return
	}
	if input.BaseCommit != "" && (input.Repository == "" || !baseCommitSHA.MatchString(input.BaseCommit)) {
		problem(w, http.StatusBadRequest, "base_commit requires a repository and a full 40-character commit SHA")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session := Session{ID: uuid.NewString(), Repository: input.Repository, BaseCommit: strings.ToLower(input.BaseCommit)}
	s.start(w, session, input.Prompt)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	session, ok := s.load(w, r)
	if ok && s.active[session.ID].kind == agentRun {
		// A terminal checkpoint can be saved just before the worker releases
		// the session. Keep polling until exports and follow-ups can proceed.
		session.Status, session.Error = running, ""
	}
	s.mu.Unlock()
	if ok {
		if session.Status == running {
			if !session.WorkspaceReady {
				session.Phase = "preparing_workspace"
			} else if calls := remainingCalls(session.Messages); len(calls) > 0 {
				session.Phase, session.ActiveTool = "running_tool", calls[0].Name
			} else {
				session.Phase = "waiting_for_model"
			}
		}
		reply(w, http.StatusOK, session)
	}
}

func (s *Server) followup(w http.ResponseWriter, r *http.Request) {
	input, err := readPrompt(w, r)
	if err != nil {
		problem(w, http.StatusBadRequest, err.Error())
		return
	}
	if input.Repository != "" || input.BaseCommit != "" {
		problem(w, http.StatusBadRequest, "repository and base_commit are set when creating the session")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.load(w, r)
	if !ok {
		return
	}
	if session.Status != completed {
		problem(w, http.StatusConflict, "follow-up messages require a completed turn")
		return
	}
	s.start(w, session, input.Prompt)
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.load(w, r)
	if !ok {
		return
	}
	if session.Status != interrupted && session.Status != failed && session.Status != canceled {
		problem(w, http.StatusConflict, "only interrupted, failed, or canceled sessions can resume")
		return
	}
	s.start(w, session, "")
}

func (s *Server) cancelTurn(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.load(w, r)
	if !ok {
		return
	}
	operation := s.active[session.ID]
	if operation.kind != agentRun || session.Status != running {
		problem(w, http.StatusConflict, "session has no running turn to cancel")
		return
	}
	operation.cancel(errCanceledByUser)
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) start(w http.ResponseWriter, session Session, prompt string) {
	if s.active[session.ID].kind != 0 {
		problem(w, http.StatusConflict, "session is busy")
		return
	}
	if s.ctx.Err() != nil || len(s.active) >= 2 {
		problem(w, http.StatusServiceUnavailable, "service is busy")
		return
	}
	if prompt != "" {
		session.Messages = append(session.Messages, llm.Message{Role: llm.RoleUser, Content: prompt})
	}
	session.Status, session.Error = running, ""
	if err := s.agent.store.save(&session); err != nil {
		log.Printf("session %s: %v", session.ID, err)
		problem(w, http.StatusInternalServerError, "could not save session")
		return
	}
	ctx, cancel := context.WithCancelCause(s.ctx)
	s.active[session.ID] = operation{kind: agentRun, cancel: cancel}
	s.workers.Add(1)
	go s.run(ctx, cancel, session)
	w.Header().Set("Location", "/v1/sessions/"+session.ID)
	reply(w, http.StatusAccepted, map[string]string{"id": session.ID, "status": running})
}

func (s *Server) run(ctx context.Context, cancel context.CancelCauseFunc, session Session) {
	defer s.release(session.ID)
	defer cancel(nil)
	if err := s.agent.run(ctx, &session); err != nil {
		log.Printf("session %s: %v", session.ID, err)
		saved, loadErr := s.agent.store.load(session.ID)
		if loadErr != nil {
			log.Printf("load failed session %s: %v", session.ID, loadErr)
			return
		}
		if saved.Status == running {
			saved.Status, saved.Error = failed, err.Error()
			switch cause := context.Cause(ctx); {
			case errors.Is(cause, errCanceledByUser):
				saved.Status, saved.Error = canceled, ""
			case errors.Is(cause, context.Canceled):
				saved.Status, saved.Error = interrupted, ""
			}
			if saveErr := s.agent.store.save(&saved); saveErr != nil {
				log.Printf("save failed session %s: %v", session.ID, saveErr)
			}
		}
	}
}

func (s *Server) release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, id)
	s.workers.Done()
}

func (s *Server) load(w http.ResponseWriter, r *http.Request) (Session, bool) {
	id := r.PathValue("id")
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		problem(w, http.StatusNotFound, "session not found")
		return Session{}, false
	}
	session, err := s.agent.store.load(id)
	switch {
	case errors.Is(err, os.ErrNotExist):
		problem(w, http.StatusNotFound, "session not found")
	case err != nil:
		log.Printf("load session %s: %v", id, err)
		problem(w, http.StatusInternalServerError, "could not load session")
	default:
		if session.Status == running && s.active[id].kind != agentRun {
			session.Status = interrupted
		}
		return session, true
	}
	return Session{}, false
}

func (s *Server) archive(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	session, ok := s.load(w, r)
	if !ok {
		s.mu.Unlock()
		return
	}
	if s.active[session.ID].kind != 0 || !session.WorkspaceReady {
		s.mu.Unlock()
		problem(w, http.StatusConflict, "workspace must be ready and idle")
		return
	}
	if s.ctx.Err() != nil || len(s.active) >= 2 {
		s.mu.Unlock()
		problem(w, http.StatusServiceUnavailable, "service is busy")
		return
	}
	s.active[session.ID] = operation{kind: workspaceExport}
	s.workers.Add(1)
	s.mu.Unlock()
	defer s.release(session.ID)

	archive, err := os.CreateTemp("", "cloud-workspace-*.tar.gz")
	if err != nil {
		problem(w, http.StatusInternalServerError, "could not create workspace archive")
		return
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	if err := s.agent.sandbox.Archive(ctx, session.ID, archive); err != nil {
		log.Printf("archive session %s: %v", session.ID, err)
		problem(w, http.StatusBadGateway, "could not export workspace")
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="workspace.tar.gz"`)
	http.ServeContent(w, r, "workspace.tar.gz", time.Time{}, archive)
}

func readPrompt(w http.ResponseWriter, r *http.Request) (request, error) {
	var input request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF {
		return input, errors.New("expected a JSON object containing a prompt")
	}
	input.Prompt = strings.TrimSpace(input.Prompt)
	if input.Prompt == "" || len(input.Prompt) > 8<<10 {
		return input, errors.New("prompt must contain 1 to 8192 bytes")
	}
	return input, nil
}

func problem(w http.ResponseWriter, status int, message string) {
	reply(w, status, map[string]string{"error": message})
}

func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
