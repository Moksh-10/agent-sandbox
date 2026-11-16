package secrets

import (
	"bytes"
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
)

func TestDummyShape(t *testing.T) {
	d := MustDummy()
	if !IsDummy(d) {
		t.Fatalf("fresh dummy not recognised: %q", d)
	}
	if IsDummy("bxds_" + strings.Repeat("a", 32)) {
		t.Fatal("wrong prefix must not pass")
	}
	if IsDummy(DummyPrefix + "ZZ") {
		t.Fatal("short/invalid hex must not pass")
	}
}

func TestReplaceLiteralsAnywhere(t *testing.T) {
	d := MustDummy()
	s := NewSubstitutor([]Binding{{Dummy: d, Real: "sk-live-REALSECRET"}})
	in := []byte("Authorization: Bearer " + d + "\nand body key=" + d)
	out := s.ReplaceLiterals(in)
	if bytes.Contains(out, []byte(d)) {
		t.Fatal("dummy survived")
	}
	if c := bytes.Count(out, []byte("sk-live-REALSECRET")); c != 2 {
		t.Fatalf("want 2 substitutions, got %d", c)
	}
}

func TestStreamCarryAcrossChunks(t *testing.T) {
	d := MustDummy()
	s := NewSubstitutor([]Binding{{Dummy: d, Real: "REAL"}})
	st := s.NewStream()
	prefix := "Bearer "
	full := prefix + d
	cut := len(prefix) + 10
	a := st.Push([]byte(full[:cut]))
	b := st.Push([]byte(full[cut:]))
	c := st.Flush()
	got := string(a) + string(b) + string(c)
	if got != "Bearer REAL" {
		t.Fatalf("got %q", got)
	}
}

func TestRewriteHTTPContentLength(t *testing.T) {
	d := MustDummy()
	real := "MUCH-LONGER-SECRET-VALUE-HERE"
	s := NewSubstitutor([]Binding{{Dummy: d, Real: real}})
	body := `{"key":"` + d + `"}`
	raw := "POST /v1 HTTP/1.1\r\nHost: api.example.com\r\nContent-Length: " +
		strconv.Itoa(len(body)) + "\r\n\r\n" + body
	out := s.RewriteHTTP([]byte(raw))
	wantLen := len(`{"key":"` + real + `"}`)
	if !bytes.Contains(out, []byte("Content-Length: "+strconv.Itoa(wantLen))) {
		t.Fatalf("Content-Length not fixed:\n%s", out)
	}
	if bytes.Contains(out, []byte(d)) {
		t.Fatal("dummy still in request")
	}
}

func TestBasicAuthRoundTrip(t *testing.T) {
	d := MustDummy()
	s := NewSubstitutor([]Binding{{Dummy: d, Real: "real-token"}})
	cred := base64.StdEncoding.EncodeToString([]byte("user:" + d))
	head := []byte("GET / HTTP/1.1\r\nHost: api.example.com\r\nAuthorization: Basic " + cred + "\r\n\r\n")
	out := s.RewriteHTTP(head)
	if bytes.Contains(out, []byte(d)) {
		t.Fatal("dummy visible after rewrite")
	}
	if !bytes.Contains(bytes.ToLower(out), []byte("authorization: basic ")) {
		t.Fatalf("basic auth missing: %s", out)
	}
}

func TestForHost(t *testing.T) {
	d1, d2 := MustDummy(), MustDummy()
	s := NewSubstitutor([]Binding{
		{Dummy: d1, Real: "A", Host: "api.exa.ai"},
		{Dummy: d2, Real: "B", Host: "other.example"},
	})
	only := s.ForHost("api.exa.ai:443")
	out := only.ReplaceLiterals([]byte(d1 + d2))
	if string(out) != "A"+d2 {
		t.Fatalf("host filter wrong: %s", out)
	}
}
