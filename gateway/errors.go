package gateway

import (
	"fmt"
	"net/http"
	"strings"
)

// Error codes form a small fixed vocabulary. The model sees "CODE: message", so
// it can tell "try again later" from "fix your arguments" without guessing.
const (
	CodeAuth        = "AUTH"
	CodeQuota       = "QUOTA"
	CodeRateLimited = "RATE_LIMITED"
	CodeBadRequest  = "BAD_REQUEST"
	CodeNotFound    = "NOT_FOUND"
	CodeIndexing    = "INDEXING"
	CodeUnavailable = "UNAVAILABLE"
	CodeTimeout     = "TIMEOUT"
	CodeUpstream    = "UPSTREAM"
)

// Error is a failure written for the model. Message never contains credentials
// or request headers; the operator-facing detail goes to the log instead.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// statusError maps an HTTP status from a service to an Error. service is the
// tool-facing name ("web_search", "documentation lookup").
func statusError(service string, status int, body []byte) *Error {
	detail := bodyMessage(body)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return errf(CodeAuth, "%s is not available: the service rejected its credentials. Continue without it.", service)
	case status == http.StatusPaymentRequired:
		return errf(CodeQuota, "%s is not available: the account is out of credits. Continue without it.", service)
	case status == http.StatusTooManyRequests:
		return errf(CodeRateLimited, "%s is rate limited right now; wait a moment or continue without it.", service)
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return errf(CodeTimeout, "%s timed out; try a narrower request.", service)
	case status >= 500:
		return errf(CodeUpstream, "%s had a server error (HTTP %d); try again later.", service, status)
	default:
		msg := fmt.Sprintf("%s rejected the request (HTTP %d)", service, status)
		if detail != "" {
			msg += ": " + detail
		}
		return &Error{Code: CodeBadRequest, Message: msg}
	}
}

// bodyMessage pulls a short human message out of an error body.
func bodyMessage(body []byte) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return ""
	}
	for _, key := range []string{`"error"`, `"message"`} {
		if i := strings.Index(s, key); i >= 0 {
			rest := s[i+len(key):]
			if j := strings.Index(rest, `"`); j >= 0 {
				rest = rest[j+1:]
				if k := strings.Index(rest, `"`); k > 0 {
					return clip(rest[:k], 200)
				}
			}
		}
	}
	return clip(s, 200)
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
