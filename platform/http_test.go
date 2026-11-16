package platform

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func serve(t *testing.T, token string, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", h)
	srv := httptest.NewServer(Wrap(Options{Service: "test", Token: token, Log: quiet, Metrics: NewMetrics()}, mux))
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, url, auth string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestAuthAndHealth(t *testing.T) {
	srv := serve(t, "s3cret", func(w http.ResponseWriter, r *http.Request) { WriteJSON(w, 200, map[string]string{"ok": "yes"}) })

	if resp := get(t, srv.URL+"/health", ""); resp.StatusCode != 200 {
		t.Fatalf("/health must be open for probes, got %d", resp.StatusCode)
	}
	if resp := get(t, srv.URL+"/v1/thing", ""); resp.StatusCode != 401 {
		t.Fatalf("missing token: %d", resp.StatusCode)
	}
	if resp := get(t, srv.URL+"/v1/thing", "Bearer wrong"); resp.StatusCode != 401 {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	if resp := get(t, srv.URL+"/v1/thing", "Bearer s3cret"); resp.StatusCode != 200 {
		t.Fatalf("right token: %d", resp.StatusCode)
	}
	// Only GET /health is open, not other methods or lookalike paths.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/health", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("POST /health should require auth, got %d", resp.StatusCode)
	}
	if resp := get(t, srv.URL+"/health/x", ""); resp.StatusCode != 401 {
		t.Fatalf("/health/x should require auth, got %d", resp.StatusCode)
	}
}

func TestNoTokenMeansOpen(t *testing.T) {
	srv := serve(t, "", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	if resp := get(t, srv.URL+"/anything", ""); resp.StatusCode != 204 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestRequestIDIsHonouredGeneratedAndInErrors(t *testing.T) {
	srv := serve(t, "", func(w http.ResponseWriter, r *http.Request) {
		Error(w, r, http.StatusNotFound, "no such thing")
	})

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/x", nil)
	req.Header.Set(HeaderRequestID, "abc123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get(HeaderRequestID) != "abc123" {
		t.Fatalf("inbound id not echoed: %q", resp.Header.Get(HeaderRequestID))
	}
	var body struct {
		Error struct {
			Message   string `json:"message"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Message != "no such thing" || body.Error.RequestID != "abc123" {
		t.Fatalf("the request id must appear in the error body so users can quote it: %+v", body)
	}

	resp2 := get(t, srv.URL+"/x", "")
	if id := resp2.Header.Get(HeaderRequestID); len(id) < 8 {
		t.Fatalf("no generated id: %q", id)
	}
}

func TestErrorShapeAndInternalErrorsAreMasked(t *testing.T) {
	srv := serve(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/boom" {
			Error(w, r, http.StatusInternalServerError, "db password is hunter2")
			return
		}
		Error(w, r, http.StatusBadRequest, "name required")
	})

	resp := get(t, srv.URL+"/bad", "")
	var shaped struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			RequestID string `json:"request_id"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&shaped)
	if resp.StatusCode != 400 || shaped.Error.Code != "bad_request" || shaped.Error.Message != "name required" || shaped.Error.RequestID == "" {
		t.Fatalf("status=%d body=%+v", resp.StatusCode, shaped)
	}

	resp = get(t, srv.URL+"/boom", "")
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 500 || strings.Contains(string(b), "hunter2") {
		t.Fatalf("500 leaked its cause: %d %s", resp.StatusCode, b)
	}
}

func TestPanicsBecomeAnErrorResponse(t *testing.T) {
	srv := serve(t, "", func(w http.ResponseWriter, r *http.Request) { panic("kaboom") })
	resp := get(t, srv.URL+"/x", "")
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 500 || strings.Contains(string(b), "kaboom") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, b)
	}
	// The server must keep serving after a panic.
	if resp := get(t, srv.URL+"/y", ""); resp.StatusCode != 500 {
		t.Fatalf("server stopped serving: %d", resp.StatusCode)
	}
}

func TestResponseErrorCarriesServerMessage(t *testing.T) {
	srv := serve(t, "", func(w http.ResponseWriter, r *http.Request) {
		Error(w, r, http.StatusNotFound, "worker not registered")
	})
	resp := get(t, srv.URL+"/x", "")
	err := ResponseError(resp, "execute")
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") || !strings.Contains(err.Error(), "worker not registered") {
		t.Fatalf("err = %v", err)
	}
}

func TestPing(t *testing.T) {
	srv := serve(t, "tok", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			WriteJSON(w, 200, map[string]string{"status": "ok"})
		}
	})
	if err := Ping(context.Background(), nil, srv.URL); err != nil {
		t.Fatalf("ping of a healthy service failed (health is unauthenticated): %v", err)
	}
	srv.Close()
	if err := Ping(context.Background(), nil, srv.URL); err == nil {
		t.Fatal("ping of a dead service succeeded")
	}
}
