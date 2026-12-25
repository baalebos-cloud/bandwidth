// Package egress decides which targets a customer may reach through a
// node. The gateway checks every CONNECT here before involving a node. The
// node then applies the same rules on its own, and also checks the
// addresses a name resolves to, which only it can see.
package egress

import (
	"errors"
	"net/netip"
	"strings"
)

var (
	ErrBadHost       = errors.New("target host is not valid")
	ErrPort          = errors.New("target port is not allowed")
	ErrPrivate       = errors.New("target address is not a public internet address")
	ErrDeniedDomain  = errors.New("target domain is not allowed")
	blockedAddresses = mustPrefixes(
		// IPv4 special-purpose ranges (IANA registry).
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", // link-local, including cloud metadata
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		// Inside 2000::/3: Teredo and other protocol assignments,
		// documentation, 6to4 (can embed a private IPv4 address).
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	)
	globalUnicastV6 = netip.MustParsePrefix("2000::/3")
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// PublicAddr reports whether ip is an ordinary public internet address.
func PublicAddr(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() && !globalUnicastV6.Contains(ip) {
		return false
	}
	for _, p := range blockedAddresses {
		if p.Contains(ip) {
			return false
		}
	}
	return ip.IsValid()
}

// Policy is the operator-controlled part of the rules.
type Policy struct {
	denied map[string]struct{}
	list   []string
}

func NewPolicy(deniedDomains []string) *Policy {
	p := &Policy{denied: make(map[string]struct{}, len(deniedDomains)), list: deniedDomains}
	for _, d := range deniedDomains {
		p.denied[d] = struct{}{}
	}
	return p
}

func (p *Policy) DeniedDomains() []string { return p.list }

// Check validates a CONNECT target and returns the host in canonical form.
func (p *Policy) Check(host string, port uint16, allowedPorts map[uint16]bool) (string, error) {
	if !allowedPorts[port] {
		return "", ErrPort
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || !PublicAddr(ip) {
			return "", ErrPrivate
		}
		return ip.Unmap().String(), nil
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if !validHostname(host) {
		return "", ErrBadHost
	}
	for d := host; ; {
		if _, ok := p.denied[d]; ok {
			return "", ErrDeniedDomain
		}
		_, parent, found := strings.Cut(d, ".")
		if !found {
			return host, nil
		}
		d = parent
	}
}

// validHostname also refuses numeric forms such as "2130706433", "0x7f.1"
// and "127.1", which some resolvers read as an IPv4 address.
func validHostname(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range []byte(l) {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	return !(last[0] >= '0' && last[0] <= '9')
}
