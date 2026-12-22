//! What this device will connect to on a customer's behalf.
//!
//! The gateway applies the same rules (gateway/egress/egress.go), but the
//! node never relies on that: this is the owner's own network, so the node
//! decides for itself. It is also the only side that sees which addresses a
//! name resolves to, so the private-address check happens here, on the
//! exact address that is then dialled.

use std::collections::HashSet;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

fn public_v4(ip: Ipv4Addr) -> bool {
    let [a, b, c, _] = ip.octets();
    !matches!(
        (a, b, c),
        (0 | 10 | 127, _, _)            // this network, private, loopback
            | (100, 64..=127, _)        // carrier-grade NAT
            | (169, 254, _)             // link-local, including cloud metadata
            | (172, 16..=31, _)
            | (192, 0, 0 | 2)
            | (192, 88, 99)
            | (192, 168, _)
            | (198, 18 | 19, _)
            | (198, 51, 100)
            | (203, 0, 113)
            | (224..=255, _, _)         // multicast, reserved, broadcast
    )
}

fn public_v6(ip: Ipv6Addr) -> bool {
    let s = ip.segments();
    // Only 2000::/3 is global unicast. This excludes loopback, link-local,
    // unique-local, multicast and NAT64 (64:ff9b::/96).
    (s[0] & 0xe000) == 0x2000
        && !(s[0] == 0x2001 && s[1] < 0x0200) // Teredo and protocol assignments
        && !(s[0] == 0x2001 && s[1] == 0x0db8) // documentation
        && s[0] != 0x2002 // 6to4 can embed a private IPv4 address
        && !(s[0] == 0x3fff && s[1] < 0x1000) // documentation
}

/// Reports whether `ip` is an ordinary public internet address.
pub fn public_addr(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => public_v4(v4),
        IpAddr::V6(v6) => match v6.to_ipv4_mapped() {
            Some(v4) => public_v4(v4),
            None => public_v6(v6),
        },
    }
}

/// Domains the operator has denied, pushed by the gateway.
#[derive(Default)]
pub struct Denylist(HashSet<String>);

impl Denylist {
    pub fn new(domains: Vec<String>) -> Self {
        Self(domains.into_iter().collect())
    }

    /// True if `host` or any parent domain of it is on the list.
    pub fn blocks(&self, host: &str) -> bool {
        let host = host.trim_end_matches('.').to_ascii_lowercase();
        let mut rest = host.as_str();
        loop {
            if self.0.contains(rest) {
                return true;
            }
            match rest.split_once('.') {
                Some((_, parent)) => rest = parent,
                None => return false,
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn refuses_every_non_public_range() {
        for ip in [
            "0.0.0.0", "10.1.2.3", "100.64.0.1", "100.127.255.255", "127.0.0.1", "169.254.169.254",
            "172.16.0.1", "172.31.255.255", "192.168.1.1", "192.0.0.1", "192.0.2.1", "192.88.99.1",
            "198.18.0.1", "198.19.255.255", "198.51.100.1", "203.0.113.1", "224.0.0.1", "240.0.0.1",
            "255.255.255.255", "::", "::1", "fe80::1", "fc00::1", "fd00:ec2::254", "ff02::1",
            "::ffff:127.0.0.1", "::ffff:169.254.169.254", "64:ff9b::7f00:1", "2002:7f00:1::",
            "2001:db8::1", "2001::1", "3fff::1",
        ] {
            assert!(!public_addr(ip.parse().unwrap()), "{ip} treated as public");
        }
    }

    #[test]
    fn allows_public_addresses() {
        for ip in [
            "1.1.1.1", "172.15.0.1", "172.32.0.1", "100.63.0.1", "100.128.0.1", "192.0.1.1",
            "2606:4700:4700::1111", "2001:4860:4860::8888", "::ffff:1.1.1.1",
        ] {
            assert!(public_addr(ip.parse().unwrap()), "{ip} treated as non-public");
        }
    }

    #[test]
    fn denylist_covers_subdomains_only() {
        let d = Denylist::new(vec!["gov.ng".into(), "bad.example".into()]);
        for h in ["gov.ng", "login.portal.gov.ng", "BAD.example", "bad.example."] {
            assert!(d.blocks(h), "{h} allowed");
        }
        for h in ["notbad.example", "example", "gov.ng.example.com", "ng"] {
            assert!(!d.blocks(h), "{h} blocked");
        }
    }
}
