package platform

import (
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// Options configures the middleware chain every service shares.
type Options struct {
	Service string
	Token   string
	Log     *slog.Logger
	Metrics *Metrics // nil means DefaultMetrics

	RatePerSecond float64 // per client address; 0 disables rate limiting
	Burst         int
	MaxBodyBytes  int64 // largest request body accepted
	MaxInFlight   int   // simultaneous requests before shedding load; 0 disables
}

// OptionsFromEnv reads the shared limits. The defaults are generous: they stop
// a runaway client, not normal traffic.
//
//	RATE_LIMIT_RPS (100), RATE_LIMIT_BURST (200), MAX_BODY_BYTES (4194304), MAX_IN_FLIGHT (256)
func OptionsFromEnv(service, token string, log *slog.Logger) (Options, error) {
	o := Options{Service: service, Token: token, Log: log, RatePerSecond: 100, Burst: 200, MaxBodyBytes: 4 << 20, MaxInFlight: 256}
	var err error
	if v := os.Getenv("RATE_LIMIT_RPS"); v != "" {
		if o.RatePerSecond, err = strconv.ParseFloat(v, 64); err != nil || o.RatePerSecond < 0 {
			return o, fmt.Errorf("RATE_LIMIT_RPS=%q: want a number >= 0 (0 disables)", v)
		}
	}
	for name, dst := range map[string]*int{"RATE_LIMIT_BURST": &o.Burst, "MAX_IN_FLIGHT": &o.MaxInFlight} {
		if v := os.Getenv(name); v != "" {
			n, e := strconv.Atoi(v)
			if e != nil || n < 0 {
				return o, fmt.Errorf("%s=%q: want an integer >= 0", name, v)
			}
			*dst = n
		}
	}
	if v := os.Getenv("MAX_BODY_BYTES"); v != "" {
		n, e := strconv.ParseInt(v, 10, 64)
		if e != nil || n < 1 {
			return o, fmt.Errorf("MAX_BODY_BYTES=%q: want a positive integer", v)
		}
		o.MaxBodyBytes = n
	}
	if o.RatePerSecond > 0 && o.Burst < 1 {
		return o, fmt.Errorf("RATE_LIMIT_BURST must be at least 1 when rate limiting is on")
	}
	return o, nil
}

// Wrap puts the standard chain around a service's routes:
//
//	request id -> access log + metrics -> panic recovery -> body limit ->
//	rate limit -> load shedding -> auth -> /metrics -> routes
//
// GET /health bypasses limits and auth (it reveals nothing) so probes always work.
func Wrap(o Options, next http.Handler) http.Handler {
	if o.Metrics == nil {
		o.Metrics = DefaultMetrics
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = 4 << 20
	}
	h := withMetricsEndpoint(o.Metrics, next)
	h = withAuth(o.Token, h)
	if o.MaxInFlight > 0 {
		h = withLoadShedding(o, h)
	}
	if o.RatePerSecond > 0 {
		h = withRateLimit(o, h)
	}
	h = withBodyLimit(o.MaxBodyBytes, h)
	return withRequestID(withAccessLog(o, withRecover(o.Log, h)))
}

// NewServer returns an http.Server with the timeouts every service should have.
// There is deliberately no WriteTimeout: the worker long-poll holds a response
// open for up to 25 seconds.
func NewServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
}

func isHealth(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Path == "/health" }

func withBodyLimit(max int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > max {
			Error(w, r, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d bytes", max))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, max)
		next.ServeHTTP(w, r)
	})
}

func withMetricsEndpoint(m *Metrics, next http.Handler) http.Handler {
	h := m.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/metrics" {
			h.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- load shedding -----------------------------------------------------------

// withLoadShedding bounds simultaneous requests. Past the bound it answers 503
// at once instead of queueing: a fast refusal lets callers back off, a growing
// queue just makes everything slow. Long-polls are exempt because each worker
// holds one open by design.
func withLoadShedding(o Options, next http.Handler) http.Handler {
	sem := make(chan struct{}, o.MaxInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHealth(r) || isLongPoll(r) {
			next.ServeHTTP(w, r)
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			next.ServeHTTP(w, r)
		default:
			o.Metrics.Inc("http_shed_total", "service", o.Service)
			o.Log.WarnContext(r.Context(), "load shed: too many requests in flight", "limit", o.MaxInFlight)
			w.Header().Set("Retry-After", "1")
			Error(w, r, http.StatusServiceUnavailable, "server is busy; retry shortly")
		}
	})
}

// ---- rate limiting -----------------------------------------------------------

func withRateLimit(o Options, next http.Handler) http.Handler {
	l := newLimiter(o.RatePerSecond, o.Burst, time.Now)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHealth(r) {
			next.ServeHTTP(w, r)
			return
		}
		ok, retryAfter := l.allow(clientKey(r))
		if !ok {
			o.Metrics.Inc("http_rate_limited_total", "service", o.Service)
			o.Log.WarnContext(r.Context(), "rate limited", "client", clientKey(r))
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(retryAfter.Seconds()))))
			Error(w, r, http.StatusTooManyRequests, "rate limit exceeded; slow down")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientKey identifies the caller by network address. X-Forwarded-For is not
// trusted: anyone could set it to dodge the limit.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiter is a token bucket per key: it refills at rate tokens per second up to
// burst, and each request spends one.
type limiter struct {
	mu        sync.Mutex
	rate      float64
	burst     float64
	now       func() time.Time
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(rate float64, burst int, now func() time.Time) *limiter {
	return &limiter{rate: rate, burst: float64(burst), now: now, buckets: map[string]*bucket{}, lastSweep: now()}
}

// allow spends a token for key, or reports how long until one is available.
func (l *limiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)

	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// sweep drops buckets that have been idle long enough to be full again, so the
// map cannot grow without bound.
func (l *limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.last) > 5*time.Minute {
			delete(l.buckets, k)
		}
	}
}
