package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLimiterTokenBucket(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newLimiter(2, 3, func() time.Time { return now }) // 2 tokens/s, burst 3

	for i := range 3 {
		if ok, _ := l.allow("a"); !ok {
			t.Fatalf("request %d inside the burst was refused", i+1)
		}
	}
	ok, wait := l.allow("a")
	if ok {
		t.Fatal("4th immediate request should be refused")
	}
	if wait < 400*time.Millisecond || wait > 600*time.Millisecond {
		t.Fatalf("retry-after = %s, want about 500ms (one token at 2/s)", wait)
	}
	if ok, _ := l.allow("other"); !ok {
		t.Fatal("limits are per client; another client must not be affected")
	}

	now = now.Add(time.Second) // refills 2 tokens
	if ok, _ := l.allow("a"); !ok {
		t.Fatal("tokens should have refilled")
	}
	if ok, _ := l.allow("a"); !ok {
		t.Fatal("second refilled token")
	}
	if ok, _ := l.allow("a"); ok {
		t.Fatal("only two tokens were refilled")
	}
}

func TestLimiterNeverExceedsBurstAfterLongIdle(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newLimiter(10, 2, func() time.Time { return now })
	l.allow("a")
	now = now.Add(time.Hour)
	allowed := 0
	for range 10 {
		if ok, _ := l.allow("a"); ok {
			allowed++
		}
	}
	if allowed != 2 {
		t.Fatalf("allowed %d after a long idle, want exactly the burst of 2", allowed)
	}
}

func TestLimiterSweepsIdleClients(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newLimiter(1, 1, func() time.Time { return now })
	for i := range 100 {
		l.allow(strconv.Itoa(i))
	}
	now = now.Add(10 * time.Minute)
	l.allow("fresh")
	if n := len(l.buckets); n != 1 {
		t.Fatalf("idle buckets were not swept: %d remain", n)
	}
}

func wrapped(o Options, h http.HandlerFunc) *httptest.Server {
	o.Log, o.Metrics = quiet, NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("/", h)
	return httptest.NewServer(Wrap(o, mux))
}

func TestRateLimitMiddleware(t *testing.T) {
	srv := wrapped(Options{RatePerSecond: 1, Burst: 2}, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	defer srv.Close()

	codes := []int{}
	var last *http.Response
	for range 4 {
		resp := get(t, srv.URL+"/v1/x", "")
		codes = append(codes, resp.StatusCode)
		last = resp
	}
	if codes[0] != 204 || codes[1] != 204 || codes[2] != 429 || codes[3] != 429 {
		t.Fatalf("codes = %v", codes)
	}
	if ra, err := strconv.Atoi(last.Header.Get("Retry-After")); err != nil || ra < 1 {
		t.Fatalf("Retry-After = %q", last.Header.Get("Retry-After"))
	}
	var body struct{ Error struct{ Code string } }
	_ = json.NewDecoder(last.Body).Decode(&body)
	if body.Error.Code != "too_many_requests" {
		t.Fatalf("error code = %q", body.Error.Code)
	}
	// Probes are never limited.
	for range 10 {
		if resp := get(t, srv.URL+"/health", ""); resp.StatusCode != 204 {
			t.Fatalf("/health was limited: %d", resp.StatusCode)
		}
	}
}

func TestLoadSheddingRefusesInsteadOfQueueing(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	srv := wrapped(Options{MaxInFlight: 2}, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/poll") || r.URL.Path == "/health" {
			w.WriteHeader(204)
			return
		}
		started <- struct{}{}
		<-release
		w.WriteHeader(200)
	})
	defer srv.Close()

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(srv.URL + "/slow")
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	<-started
	<-started // both slots are now held

	resp := get(t, srv.URL+"/slow", "")
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("third request: status=%d retry-after=%q, want an immediate 503", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if resp := get(t, srv.URL+"/internal/workers/w1/poll", ""); resp.StatusCode != 204 {
		t.Fatalf("long-polls are exempt from shedding, got %d", resp.StatusCode)
	}
	if resp := get(t, srv.URL+"/health", ""); resp.StatusCode != 200 && resp.StatusCode != 204 {
		t.Fatalf("health must answer while busy, got %d", resp.StatusCode)
	}
	close(release)
	wg.Wait()
}

func TestBodyLimit(t *testing.T) {
	srv := wrapped(Options{MaxBodyBytes: 100}, func(w http.ResponseWriter, r *http.Request) {
		var v map[string]string
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			Error(w, r, 400, err.Error())
			return
		}
		w.WriteHeader(204)
	})
	defer srv.Close()

	small, _ := http.Post(srv.URL+"/x", "application/json", strings.NewReader(`{"a":"b"}`))
	small.Body.Close()
	if small.StatusCode != 204 {
		t.Fatalf("small body: %d", small.StatusCode)
	}

	big := `{"a":"` + strings.Repeat("x", 500) + `"}`
	resp, _ := http.Post(srv.URL+"/x", "application/json", strings.NewReader(big))
	resp.Body.Close()
	if resp.StatusCode != 413 {
		t.Fatalf("declared-size body over the limit: %d, want 413", resp.StatusCode)
	}

	// A body whose size is not declared up front is still cut off while reading.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/x", io_NopReader(big))
	req.ContentLength = -1
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == 204 {
		t.Fatal("a chunked oversized body was accepted")
	}
}

func io_NopReader(s string) *bytes.Reader { return bytes.NewReader([]byte(s)) }

func TestMetricsEndpointNeedsAuthAndCountsRoutes(t *testing.T) {
	m := NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/sessions/{id}/wake", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) })
	srv := httptest.NewServer(Wrap(Options{Service: "svc", Token: "tok", Log: quiet, Metrics: m}, mux))
	defer srv.Close()

	for _, id := range []string{"a", "b", "c"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/sessions/"+id+"/wake", nil)
		req.Header.Set("Authorization", "Bearer tok")
		resp, _ := http.DefaultClient.Do(req)
		resp.Body.Close()
	}

	if resp := get(t, srv.URL+"/metrics", ""); resp.StatusCode != 401 {
		t.Fatalf("/metrics must require auth, got %d", resp.StatusCode)
	}
	resp := get(t, srv.URL+"/metrics", "Bearer tok")
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	out := buf.String()
	// One series for the route pattern, not one per session id.
	want := `http_requests_total{route="POST /v1/sessions/{id}/wake",service="svc",status="2xx"} 3`
	if resp.StatusCode != 200 || !strings.Contains(out, want) {
		t.Fatalf("status=%d, want line %q in:\n%s", resp.StatusCode, want, out)
	}
	if !strings.Contains(out, "# TYPE http_request_duration_seconds histogram") {
		t.Fatalf("no latency histogram:\n%s", out)
	}
}

func TestMetricsFormat(t *testing.T) {
	m := NewMetrics()
	m.Describe("jobs_total", "Jobs processed.")
	m.Inc("jobs_total", "status", "ok")
	m.Inc("jobs_total", "status", "ok")
	m.Add("jobs_total", 3, "status", "failed")
	m.Set("queue_depth", 7)
	m.Set("queue_depth", 4)
	m.Observe("latency_seconds", 0.03, "op", `a"b`)
	m.Observe("latency_seconds", 3, "op", `a"b`)

	var rec strings.Builder
	rec.WriteString(m.render())
	out := rec.String()
	for _, want := range []string{
		"# HELP jobs_total Jobs processed.",
		"# TYPE jobs_total counter",
		`jobs_total{status="failed"} 3`,
		`jobs_total{status="ok"} 2`,
		"# TYPE queue_depth gauge",
		"queue_depth 4",
		`latency_seconds_bucket{op="a\"b",le="0.05"} 1`, // cumulative: only the 0.03 sample
		`latency_seconds_bucket{op="a\"b",le="5"} 2`,
		`latency_seconds_bucket{op="a\"b",le="+Inf"} 2`,
		`latency_seconds_count{op="a\"b"} 2`,
		`latency_seconds_sum{op="a\"b"} 3.03`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Label order must not create duplicate series.
	m.Inc("x_total", "b", "2", "a", "1")
	m.Inc("x_total", "a", "1", "b", "2")
	if !strings.Contains(m.render(), `x_total{a="1",b="2"} 2`) {
		t.Fatalf("label order created separate series:\n%s", m.render())
	}
}

func TestOptionsFromEnv(t *testing.T) {
	o, err := OptionsFromEnv("svc", "tok", quiet)
	if err != nil || o.RatePerSecond != 100 || o.Burst != 200 || o.MaxInFlight != 256 || o.MaxBodyBytes != 4<<20 {
		t.Fatalf("defaults wrong: %+v %v", o, err)
	}
	t.Setenv("RATE_LIMIT_RPS", "0")
	if o, err := OptionsFromEnv("svc", "tok", quiet); err != nil || o.RatePerSecond != 0 {
		t.Fatalf("0 should disable limiting: %+v %v", o, err)
	}
	for name, val := range map[string]string{"RATE_LIMIT_RPS": "fast", "RATE_LIMIT_BURST": "-1", "MAX_IN_FLIGHT": "x", "MAX_BODY_BYTES": "0"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RATE_LIMIT_RPS", "10")
			t.Setenv(name, val)
			if _, err := OptionsFromEnv("svc", "tok", quiet); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%q accepted: %v", name, val, err)
			}
		})
	}
	t.Setenv("RATE_LIMIT_RPS", "10")
	t.Setenv("RATE_LIMIT_BURST", "0")
	if _, err := OptionsFromEnv("svc", "tok", quiet); err == nil {
		t.Fatal("rate limiting with a zero burst would refuse everything")
	}
}

// ---- logging ---------------------------------------------------------------

func TestLoggerShape(t *testing.T) {
	var buf bytes.Buffer
	log := newLogger("harness", &buf, "info", "json")
	ctx := WithSession(WithRequestID(context.Background(), "req-1"), "sess-9")

	log.DebugContext(ctx, "hidden at info level")
	log.InfoContext(ctx, "hello", "n", 3, "api_key", "sk-live-123", "Authorization", "Bearer abc", "ok_field", "visible")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("debug line leaked at info level: %v", lines)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, lines[0])
	}
	if rec["service"] != "harness" || rec["request_id"] != "req-1" || rec["session"] != "sess-9" || rec["msg"] != "hello" {
		t.Fatalf("record = %v", rec)
	}
	if rec["api_key"] != "[redacted]" || rec["Authorization"] != "[redacted]" || rec["ok_field"] != "visible" {
		t.Fatalf("redaction wrong: %v", rec)
	}
	if strings.Contains(lines[0], "sk-live-123") || strings.Contains(lines[0], "Bearer abc") {
		t.Fatal("a secret reached the log output")
	}
}

func TestLoggerLevelsAndFallback(t *testing.T) {
	var buf bytes.Buffer
	newLogger("s", &buf, "debug", "").Debug("d")
	if !strings.Contains(buf.String(), `"msg":"d"`) {
		t.Fatalf("debug level not honoured: %s", buf.String())
	}

	buf.Reset()
	log := newLogger("s", &buf, "loud", "")
	if !strings.Contains(buf.String(), "unknown LOG_LEVEL") {
		t.Fatalf("a bad level should be reported, got %q", buf.String())
	}
	buf.Reset()
	log.Info("i")
	if !strings.Contains(buf.String(), `"msg":"i"`) {
		t.Fatal("fallback level should be info")
	}

	buf.Reset()
	newLogger("s", &buf, "warn", "text").Info("quiet")
	if buf.Len() != 0 {
		t.Fatalf("info logged at warn level: %s", buf.String())
	}
	newLogger("s", &buf, "", "text").Info("hello")
	if !strings.Contains(buf.String(), "msg=hello") {
		t.Fatalf("text format not used: %s", buf.String())
	}
}

func TestLoggerExplicitAttrsWinOverContext(t *testing.T) {
	var buf bytes.Buffer
	log := newLogger("s", &buf, "info", "json")
	ctx := WithRequestID(context.Background(), "from-ctx")
	log.InfoContext(ctx, "x", "request_id", "explicit")
	if strings.Count(buf.String(), "request_id") != 1 || !strings.Contains(buf.String(), "explicit") {
		t.Fatalf("duplicate or overridden request_id: %s", buf.String())
	}
	_ = slog.Default
}
