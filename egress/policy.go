// Package egress is the host-side path where secrets may exist: an allowlisted
// forward proxy that either denies, splices (no inspect), or substitutes
// dummy tokens for real ones. Learning stand-in for
// https://boxd.sh/blog/a-secret-the-machine-never-has/
package egress

import (
	"errors"
	"net"
	"strings"

	"github.com/Moksh-10/agent-sandbox/secrets"
)

// Verdict is the three-way decision for one outbound flow.
type Verdict int

const (
	Deny Verdict = iota
	Splice
	Substitute
)

func (v Verdict) String() string {
	switch v {
	case Deny:
		return "deny"
	case Splice:
		return "splice"
	case Substitute:
		return "substitute"
	default:
		return "unknown"
	}
}

// Policy maps hosts to what we are allowed to do.
type Policy struct {
	// Allow is the host allowlist. A host not listed is Deny.
	Allow map[string]Verdict
	Sub   *secrets.Substitutor
}

// Decide looks up host (from SNI / Host header). Hostnames are lowercased;
// a trailing port is ignored.
func (p *Policy) Decide(host string) (Verdict, *secrets.Substitutor) {
	if p == nil {
		return Deny, nil
	}
	host = normalizeHost(host)
	v, ok := p.Allow[host]
	if !ok {
		return Deny, nil
	}
	if v == Substitute {
		return Substitute, p.Sub.ForHost(host)
	}
	return v, nil
}

func normalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// ResolvePublicIPv4 resolves name and refuses anything that is not a public
// IPv4 address — the upstream must be the NAME the guest asked for, never the
// address it dialled (closes SNI / destination mismatch).
func ResolvePublicIPv4(host string) (net.IP, error) {
	host = normalizeHost(host)
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		v4 := ip.To4()
		if v4 == nil {
			continue
		}
		if isPublicIPv4(v4) {
			return v4, nil
		}
	}
	return nil, ErrNoPublicIPv4
}

// ErrNoPublicIPv4 means the name resolved only to private/loopback addresses.
var ErrNoPublicIPv4 = errors.New("no public IPv4 for host")

func isPublicIPv4(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
		return false
	}
	if ip[0] == 10 {
		return false
	}
	if ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31 {
		return false
	}
	if ip[0] == 192 && ip[1] == 168 {
		return false
	}
	if ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127 { // CGNAT
		return false
	}
	return true
}
