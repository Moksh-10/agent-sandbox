package egress

import (
	"net"
	"testing"

	"github.com/Moksh-10/agent-sandbox/secrets"
)

func TestPolicyDecide(t *testing.T) {
	d := secrets.MustDummy()
	p := &Policy{
		Allow: map[string]Verdict{
			"api.exa.ai":      Substitute,
			"example.com":     Splice,
			"blocked.example": Deny,
		},
		Sub: secrets.NewSubstitutor([]secrets.Binding{{Dummy: d, Real: "REAL", Host: "api.exa.ai"}}),
	}
	v, sub := p.Decide("API.Exa.AI:443")
	if v != Substitute || sub.Empty() {
		t.Fatalf("want substitute with tokens, got %v empty=%v", v, sub.Empty())
	}
	if v, _ := p.Decide("example.com"); v != Splice {
		t.Fatalf("splice: %v", v)
	}
	if v, _ := p.Decide("evil.com"); v != Deny {
		t.Fatalf("unknown must deny: %v", v)
	}
}

func TestIsPublicIPv4(t *testing.T) {
	cases := map[string]bool{
		"8.8.8.8":        true,
		"1.1.1.1":        true,
		"10.0.0.1":       false,
		"192.168.1.1":    false,
		"172.16.0.1":     false,
		"127.0.0.1":      false,
		"100.64.0.1":     false,
	}
	for s, want := range cases {
		ip := net.ParseIP(s).To4()
		if got := isPublicIPv4(ip); got != want {
			t.Errorf("%s: got %v want %v", s, got, want)
		}
	}
}
