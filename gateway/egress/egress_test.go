package egress

import (
	"errors"
	"net/netip"
	"testing"
)

func TestPublicAddr(t *testing.T) {
	blocked := []string{
		"0.0.0.0", "10.1.2.3", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255",
		"192.168.1.1", "192.0.2.1", "198.18.0.1", "224.0.0.1", "255.255.255.255",
		"::", "::1", "fe80::1", "fc00::1", "fd00:ec2::254", "ff02::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254",
		"64:ff9b::7f00:1", "2002:7f00:1::", "2001:db8::1", "2001::1",
	}
	for _, s := range blocked {
		if PublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s treated as public", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "172.15.0.1", "172.32.0.1", "100.128.0.1", "2606:4700:4700::1111", "2001:4860:4860::8888"} {
		if !PublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s treated as non-public", s)
		}
	}
}

func TestCheck(t *testing.T) {
	p := NewPolicy([]string{"gov.ng", "bad.example"})
	ports := map[uint16]bool{80: true, 443: true}
	for _, c := range []struct {
		host string
		port uint16
		want error
	}{
		{"example.com", 443, nil},
		{"Example.COM.", 80, nil},
		{"1.1.1.1", 443, nil},
		{"notbad.example", 443, nil},
		{"example.com", 22, ErrPort},
		{"bad.example", 443, ErrDeniedDomain},
		{"BAD.example.", 443, ErrDeniedDomain},
		{"login.portal.gov.ng", 443, ErrDeniedDomain},
		{"169.254.169.254", 80, ErrPrivate},
		{"::ffff:10.0.0.1", 443, ErrPrivate},
		{"fe80::1%eth0", 443, ErrPrivate},
		{"2130706433", 80, ErrBadHost},
		{"0x7f.1", 80, ErrBadHost},
		{"127.1", 80, ErrBadHost},
		{"0177.0.0.1", 80, ErrBadHost},
		{"", 80, ErrBadHost},
		{"a b.com", 80, ErrBadHost},
		{"bücher.example", 80, ErrBadHost},
	} {
		if _, err := p.Check(c.host, c.port, ports); !errors.Is(err, c.want) {
			t.Errorf("Check(%q, %d) = %v, want %v", c.host, c.port, err, c.want)
		}
	}
}
