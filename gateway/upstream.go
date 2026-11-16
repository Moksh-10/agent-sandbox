package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Moksh-10/agent-sandbox/retry"
)

// maxRetryAfter is the longest server-requested wait we will sit through; past
// that we report rate limiting to the model instead of stalling the run.
const maxRetryAfter = 20 * time.Second

// upstream is the shared transport for one third-party API. Everything that
// makes outbound calls safe lives here, once: a concurrency cap, a circuit
// breaker, jittered retries, a timeout per attempt, a body size limit, and no
// redirect following (so credentials never follow a redirect elsewhere).
type upstream struct {
	name    string // short label for logs and messages, e.g. "exa"
	base    string
	auth    func(*http.Request)
	client  *http.Client
	policy  retry.Policy
	breaker *retry.Breaker
	sem     chan struct{}
	timeout time.Duration
	maxBody int64
	log     *slog.Logger

	// retryStatus lists extra statuses worth retrying beyond 429 and 5xx.
	retryStatus map[int]bool
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (u *upstream) do(ctx context.Context, build func(context.Context) (*http.Request, error)) (response, error) {
	select {
	case u.sem <- struct{}{}:
		defer func() { <-u.sem }()
	case <-ctx.Done():
		return response{}, errf(CodeTimeout, "gave up waiting for a free %s slot", u.name)
	}
	if err := u.breaker.Allow(); err != nil {
		return response{}, errf(CodeUnavailable, "%s is temporarily unavailable after repeated failures; try again later or continue without it.", u.name)
	}

	// Every exit must tell the breaker something, or a half-open probe could
	// be left holding the only slot forever.
	recorded := false
	fail := func() { recorded = true; u.breaker.Failure() }
	succeed := func() { recorded = true; u.breaker.Success() }
	defer func() {
		if !recorded {
			u.breaker.Neutral()
		}
	}()

	var last response
	err := retry.Do(ctx, u.policy, func(attempt int) error {
		attemptCtx, cancel := context.WithTimeout(ctx, u.timeout)
		defer cancel()
		req, err := build(attemptCtx)
		if err != nil {
			return retry.Permanent(errf(CodeBadRequest, "could not build the request: %v", err))
		}
		u.auth(req)
		req.Header.Set("User-Agent", "agent-sandbox")

		resp, err := u.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return retry.Permanent(ctx.Err())
			}
			fail()
			u.log.Warn("upstream request failed", "upstream", u.name, "attempt", attempt, "error", cause(err))
			return retry.Retryable(errf(CodeUpstream, "could not reach %s: %s", u.name, cause(err)), 0)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, u.maxBody+1))
		if err != nil {
			fail()
			return retry.Retryable(errf(CodeUpstream, "reading the %s response failed: %s", u.name, cause(err)), 0)
		}
		if int64(len(body)) > u.maxBody {
			return retry.Permanent(errf(CodeUpstream, "%s returned an unexpectedly large response; narrow the request.", u.name))
		}
		last = response{status: resp.StatusCode, header: resp.Header, body: body}

		switch s := resp.StatusCode; {
		case s == http.StatusTooManyRequests:
			// The service is asking us to slow down; that is not an outage.
			after := retryAfter(resp.Header)
			if after > maxRetryAfter {
				return retry.Permanent(errf(CodeRateLimited, "%s is rate limited for about %d seconds; continue without it.", u.name, int(after.Seconds())))
			}
			return retry.Retryable(statusError(u.name, s, body), after)
		case s >= 500:
			fail()
			u.log.Warn("upstream server error", "upstream", u.name, "status", s, "attempt", attempt)
			return retry.Retryable(statusError(u.name, s, body), retryAfter(resp.Header))
		case u.retryStatus[s]:
			succeed()
			return retry.Retryable(errf(CodeIndexing, "%s is still preparing this request (HTTP %d); try again shortly.", u.name, s), retryAfter(resp.Header))
		}
		succeed()
		return nil
	})
	if err != nil {
		var ge *Error
		switch {
		case errors.As(err, &ge):
			return response{}, ge
		case errors.Is(err, context.DeadlineExceeded):
			return response{}, errf(CodeTimeout, "%s did not answer in time.", u.name)
		default:
			return response{}, err
		}
	}
	return last, nil
}

// cause strips the request URL from a transport error: it is noise, and the
// query string can contain the user's text.
func cause(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return clip(err.Error(), 160)
}

func retryAfter(h http.Header) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}
