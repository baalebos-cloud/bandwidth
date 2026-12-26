package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"testing"
)

func TestNormalizeDomain(t *testing.T) {
	for in, want := range map[string]string{
		"Example.COM": "example.com", "*.example.com": "example.com", " example.com. ": "example.com",
		"gov": "gov", "xn--bcher-kva.example": "xn--bcher-kva.example",
		"": "", "http://x.com": "", "a..b": "", "-a.com": "", "bücher.example": "", "a.com/x": "",
	} {
		got, err := normalizeDomain(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("normalizeDomain(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// keyedNode registers a node with a real device key.
func keyedNode(t *testing.T, s *Store) (string, ed25519.PrivateKey) {
	t.Helper()
	userID, _ := fundedUser(t, s, 0)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	n, err := s.RegisterNode(userID, "keyed-"+randomHex(4), base64.StdEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	return n.ID, priv
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestAuthenticateNode(t *testing.T) {
	s := testStore(t)
	id, key := keyedNode(t, s)
	otherID, _ := keyedNode(t, s)
	challenge, fp := randomBytes(32), randomBytes(32)
	sig := ed25519.Sign(key, nodeAuthMessage(challenge, fp, id))

	for name, try := range map[string]func() error{
		"another challenge":   func() error { _, err := s.AuthenticateNode(id, randomBytes(32), fp, sig); return err },
		"another certificate": func() error { _, err := s.AuthenticateNode(id, challenge, randomBytes(32), sig); return err },
		"another node":        func() error { _, err := s.AuthenticateNode(otherID, challenge, fp, sig); return err },
		"empty signature":     func() error { _, err := s.AuthenticateNode(id, challenge, fp, nil); return err },
		"malformed node id":   func() error { _, err := s.AuthenticateNode("nope", challenge, fp, sig); return err },
	} {
		if err := try(); !errors.Is(err, errNodeAuth) {
			t.Errorf("%s: want errNodeAuth, got %v", name, err)
		}
	}
	var status string
	s.db.QueryRow(`SELECT status FROM nodes WHERE id=$1`, id).Scan(&status)
	if status != "pending_verification" {
		t.Fatalf("failed logins changed the status to %q", status)
	}

	if _, err := s.AuthenticateNode(id, challenge, fp, sig); err != nil {
		t.Fatal(err)
	}
	s.db.QueryRow(`SELECT status FROM nodes WHERE id=$1`, id).Scan(&status)
	if status != "active" {
		t.Fatalf("status %q after a valid proof, want active", status)
	}

	// A node registered without a key can never open a tunnel.
	_, keyless := fundedUser(t, s, 0)
	if _, err := s.AuthenticateNode(keyless, challenge, fp, sig); !errors.Is(err, errNodeAuth) {
		t.Fatalf("keyless node: want errNodeAuth, got %v", err)
	}

	for _, change := range []string{`status='banned'`, `status='active', is_datacenter_asn=true`} {
		if _, err := s.db.Exec(`UPDATE nodes SET `+change+` WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AuthenticateNode(id, challenge, fp, sig); !errors.Is(err, errNodeIneligible) {
			t.Errorf("%s: want errNodeIneligible, got %v", change, err)
		}
	}
}

func TestReRegisteringReplacesOrKeepsTheKey(t *testing.T) {
	s := testStore(t)
	userID, _ := fundedUser(t, s, 0)
	k1, k2 := base64.StdEncoding.EncodeToString(randomBytes(32)), base64.StdEncoding.EncodeToString(randomBytes(32))
	stored := func(id string) (k string) {
		s.db.QueryRow(`SELECT public_key FROM nodes WHERE id=$1`, id).Scan(&k)
		return
	}
	a, _ := s.RegisterNode(userID, "dev", k1)
	s.RegisterNode(userID, "dev", "")
	if stored(a.ID) != k1 {
		t.Fatal("registering without a key wiped the stored key")
	}
	s.db.Exec(`UPDATE nodes SET status='banned' WHERE id=$1`, a.ID)
	b, _ := s.RegisterNode(userID, "dev", k2)
	if b.ID != a.ID || stored(a.ID) != k2 {
		t.Fatal("key was not rotated on the same node")
	}
	if b.Status != "banned" {
		t.Fatalf("re-registering reports status %q; a ban must survive it", b.Status)
	}
}

func TestHeartbeatDropsBannedNodes(t *testing.T) {
	s := testStore(t)
	ok, _ := keyedNode(t, s)
	banned, _ := keyedNode(t, s)
	s.db.Exec(`UPDATE nodes SET status='banned' WHERE id=$1`, banned)
	got, err := s.HeartbeatNodes([]string{ok, banned})
	if err != nil || len(got) != 1 || got[0] != ok {
		t.Fatalf("got %v, %v; want only %s", got, err, ok)
	}
}

func TestOpenRelaySessionGates(t *testing.T) {
	s := testStore(t)
	nodeID, _ := keyedNode(t, s)
	ent := mustRegisterEnterprise(t, s, "Relay Co")
	if _, err := s.OpenRelaySession("gw", "sk_test_unknown", nodeID); !errors.Is(err, errUnknownAPIKey) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := s.OpenRelaySession("gw", ent.APIKey, nodeID); !errors.Is(err, errEnterpriseNotApproved) {
		t.Fatalf("pending KYB: %v", err)
	}
	s.ApproveEnterpriseClient(ent.ID)
	if _, err := s.OpenRelaySession("gw", ent.APIKey, nodeID); !errors.Is(err, errNoLease) {
		t.Fatalf("no lease: %v", err)
	}
	s.TopUpCustomer(ent.ID, 1000, "RELAY-"+randomHex(8), "")
	mustLease(t, s, "gw", ent.ID)
	if _, err := s.OpenRelaySession("", ent.APIKey, nodeID); !errors.Is(err, errNoLease) {
		t.Fatalf("a gateway from before metering: %v", err)
	}
	id, err := s.OpenRelaySession("gw", ent.APIKey, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	var status string
	s.db.QueryRow(`SELECT status FROM bandwidth_sessions WHERE session_id=$1`, id).Scan(&status)
	if status != "active" {
		t.Fatalf("session is %q, want it already claimed (active)", status)
	}
	s.db.Exec(`UPDATE nodes SET status='banned' WHERE id=$1`, nodeID)
	if _, err := s.OpenRelaySession("gw", ent.APIKey, nodeID); !errors.Is(err, errNodeIneligible) {
		t.Fatalf("banned node: %v", err)
	}
}
