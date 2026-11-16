package secrets

import (
	"bytes"
	"encoding/base64"
	"strconv"
	"strings"
)

// Binding maps one dummy (what the sandbox holds) to the real secret (what
// only the egress side may know).
type Binding struct {
	Dummy string
	Real  string
	// Host is the allowlisted hostname this secret may be used for (SNI / Host).
	// Empty means "any host that is already allowed to Substitute".
	Host string
}

// Substitutor is a pure function over byte slices: no sockets, no async.
// That is what makes it testable to exhaustion (boxd's point).
type Substitutor struct {
	tokens []Binding
}

// NewSubstitutor keeps only well-formed dummy→real pairs.
func NewSubstitutor(bindings []Binding) *Substitutor {
	var tokens []Binding
	for _, b := range bindings {
		if !IsDummy(b.Dummy) || b.Real == "" {
			continue
		}
		tokens = append(tokens, b)
	}
	return &Substitutor{tokens: tokens}
}

// Empty reports whether any substitution would ever fire.
func (s *Substitutor) Empty() bool {
	return s == nil || len(s.tokens) == 0
}

// ForHost returns a substitutor limited to bindings for host (and host-less
// bindings). Host matching is case-insensitive and ignores a trailing port.
func (s *Substitutor) ForHost(host string) *Substitutor {
	if s == nil {
		return &Substitutor{}
	}
	host = stripPort(strings.ToLower(host))
	var out []Binding
	for _, b := range s.tokens {
		if b.Host == "" || stripPort(strings.ToLower(b.Host)) == host {
			out = append(out, b)
		}
	}
	return &Substitutor{tokens: out}
}

func stripPort(host string) string {
	if i := strings.LastIndex(host, ":"); i > 0 && !strings.Contains(host, "]") {
		return host[:i]
	}
	return host
}

// ReplaceLiterals finds every dummy anywhere in input and swaps the real value.
// No HTTP awareness: headers, query, JSON body, form fields — all the same.
func (s *Substitutor) ReplaceLiterals(input []byte) []byte {
	if s.Empty() || len(input) == 0 {
		return append([]byte(nil), input...)
	}
	out := make([]byte, 0, len(input))
	i := 0
outer:
	for i < len(input) {
		for _, t := range s.tokens {
			dummy := []byte(t.Dummy)
			if bytes.HasPrefix(input[i:], dummy) {
				out = append(out, t.Real...)
				i += len(dummy)
				continue outer
			}
		}
		out = append(out, input[i])
		i++
	}
	return out
}

// Stream holds a possible dummy prefix so a token split across two reads is
// still substituted (TCP does not care about our token boundaries).
type Stream struct {
	sub   *Substitutor
	carry []byte
}

func (s *Substitutor) NewStream() *Stream {
	return &Stream{sub: s}
}

// Push returns substituted bytes that are safe to forward. A trailing proper
// prefix of any dummy is held until a later Push or Flush completes it.
func (st *Stream) Push(chunk []byte) []byte {
	if st == nil || st.sub.Empty() {
		return append([]byte(nil), chunk...)
	}
	buf := append(st.carry, chunk...)
	out := make([]byte, 0, len(buf))
	i := 0
outer:
	for i < len(buf) {
		for _, t := range st.sub.tokens {
			d := []byte(t.Dummy)
			if i+len(d) <= len(buf) && bytes.Equal(buf[i:i+len(d)], d) {
				out = append(out, t.Real...)
				i += len(d)
				continue outer
			}
			if i < len(buf) && len(d) > len(buf)-i && bytes.HasPrefix(d, buf[i:]) {
				st.carry = append([]byte(nil), buf[i:]...)
				return out
			}
		}
		if st.sub.prefixOfDummy(buf[i:]) {
			st.carry = append([]byte(nil), buf[i:]...)
			return out
		}
		out = append(out, buf[i])
		i++
	}
	st.carry = nil
	return out
}

func (s *Substitutor) prefixOfDummy(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, t := range s.tokens {
		d := []byte(t.Dummy)
		if len(b) < len(d) && bytes.HasPrefix(d, b) {
			return true
		}
	}
	return false
}

// Flush emits any held carry (end of stream).
func (st *Stream) Flush() []byte {
	if st == nil || len(st.carry) == 0 {
		return nil
	}
	out := st.sub.ReplaceLiterals(st.carry)
	st.carry = nil
	return out
}

// RewriteHTTP applies literal substitution to a request and, when the body
// length changes, fixes Content-Length so the upstream does not hang or truncate.
func (s *Substitutor) RewriteHTTP(raw []byte) []byte {
	if s.Empty() {
		return append([]byte(nil), raw...)
	}
	head, body, ok := splitHTTP(raw)
	if !ok {
		return s.ReplaceLiterals(raw)
	}
	newHead := s.ReplaceLiterals(head)
	newBody := s.ReplaceLiterals(body)
	newHead = s.rewriteBasicAuth(newHead)
	if len(newBody) != len(body) {
		newHead = setContentLength(newHead, len(newBody))
	}
	out := make([]byte, 0, len(newHead)+len(newBody))
	out = append(out, newHead...)
	out = append(out, newBody...)
	return out
}

// rewriteBasicAuth decodes Authorization: Basic, substitutes inside, re-encodes.
// Runs after literal replace because base64 hides the dummy from the scan.
func (s *Substitutor) rewriteBasicAuth(head []byte) []byte {
	lines := bytes.Split(head, []byte("\r\n"))
	for i, line := range lines {
		lower := bytes.ToLower(line)
		if !bytes.HasPrefix(lower, []byte("authorization:")) {
			continue
		}
		parts := bytes.SplitN(line, []byte(":"), 2)
		if len(parts) != 2 {
			continue
		}
		val := bytes.TrimSpace(parts[1])
		if len(val) < 6 || !bytes.EqualFold(val[:6], []byte("Basic ")) {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(string(val[6:]))
		if err != nil {
			continue
		}
		replaced := s.ReplaceLiterals(decoded)
		if bytes.Equal(replaced, decoded) {
			continue
		}
		enc := base64.StdEncoding.EncodeToString(replaced)
		lines[i] = []byte("Authorization: Basic " + enc)
	}
	return bytes.Join(lines, []byte("\r\n"))
}

func splitHTTP(raw []byte) (head, body []byte, ok bool) {
	idx := bytes.Index(raw, []byte("\r\n\r\n"))
	if idx < 0 {
		return nil, nil, false
	}
	return raw[:idx+4], raw[idx+4:], true
}

func setContentLength(head []byte, n int) []byte {
	lines := bytes.Split(head, []byte("\r\n"))
	found := false
	cl := []byte("Content-Length: " + strconv.Itoa(n))
	for i, line := range lines {
		if i == len(lines)-1 && len(line) == 0 {
			continue
		}
		if bytes.HasPrefix(bytes.ToLower(line), []byte("content-length:")) {
			lines[i] = cl
			found = true
		}
	}
	if !found && len(lines) >= 2 {
		// Insert before the trailing empty line that ends the headers.
		insert := len(lines) - 1
		if insert < 1 {
			insert = 1
		}
		lines = append(lines[:insert], append([][]byte{cl}, lines[insert:]...)...)
	}
	return bytes.Join(lines, []byte("\r\n"))
}
