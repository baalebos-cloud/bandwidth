package main

import (
	"strings"
	"testing"
	"time"
)

func TestUserTokenRoundTrip(t *testing.T) {
	tok := generateUserToken("+2348000000001", time.Hour)
	uid, err := validateUserToken(tok)
	if err != nil || uid != "+2348000000001" {
		t.Fatalf("round trip failed: uid=%q err=%v", uid, err)
	}
}

func TestUserTokenRejectsTamperedPayload(t *testing.T) {
	tok := generateUserToken("alice", time.Hour)
	parts := strings.Split(tok, ".")
	other := strings.Split(generateUserToken("mallory", time.Hour), ".")
	forged := parts[0] + "." + other[1] + "." + parts[2]
	if _, err := validateUserToken(forged); err == nil {
		t.Fatal("token with swapped payload was accepted")
	}
}

func TestUserTokenRejectsExpired(t *testing.T) {
	tok := generateUserToken("alice", -time.Second)
	if _, err := validateUserToken(tok); err == nil {
		t.Fatal("expired token was accepted")
	}
}

func TestUserTokenRejectsMalformed(t *testing.T) {
	for _, tok := range []string{"", "a.b", "a.b.c.d", "!!.!!.!!"} {
		if _, err := validateUserToken(tok); err == nil {
			t.Errorf("malformed token %q was accepted", tok)
		}
	}
}

func TestUserTokenRejectsWrongAudience(t *testing.T) {
	c := newClaims("alice", time.Hour, 0)
	c.Audience = "something-else"
	if _, err := validateUserToken(signToken(c)); err == nil {
		t.Fatal("token for another audience was accepted")
	}
	c = newClaims("alice", time.Hour, 0)
	c.Issuer = "someone-else"
	if _, err := validateUserToken(signToken(c)); err == nil {
		t.Fatal("token from another issuer was accepted")
	}
}

func TestUserTokenRejectsAlgNone(t *testing.T) {
	tok := generateUserToken("alice", time.Hour)
	parts := strings.Split(tok, ".")
	none := b64url([]byte(`{"alg":"none","typ":"JWT"}`))
	if _, err := validateUserToken(none + "." + parts[1] + "."); err == nil {
		t.Fatal("alg=none token was accepted")
	}
}

func TestUserTokenCarriesUniqueJTI(t *testing.T) {
	a, _ := parseUserToken(generateUserToken("alice", time.Hour))
	b, _ := parseUserToken(generateUserToken("alice", time.Hour))
	if a == nil || b == nil || a.JTI == "" || a.JTI == b.JTI {
		t.Fatalf("expected distinct non-empty jti, got %+v %+v", a, b)
	}
	if a.OrigIat == 0 || a.OrigIat != a.IssuedAt {
		t.Fatalf("orig_iat should equal iat on a fresh login: %+v", a)
	}
}

func TestOTPHashIsKeyed(t *testing.T) {
	h := hashOTP("+2348030000000", "123456")
	old := authSecret
	authSecret = []byte("another-secret-another-secret-xx")
	defer func() { authSecret = old }()
	if hashOTP("+2348030000000", "123456") == h {
		t.Fatal("OTP hash does not depend on AUTH_SECRET")
	}
}

func TestNormalizePhone(t *testing.T) {
	ok := map[string]string{
		"+2348030000000":     "+2348030000000",
		"08030000000":        "+2348030000000",
		"0803 000 0000":      "+2348030000000",
		"002348030000000":    "+2348030000000",
		"+44 (20) 7946-0958": "+442079460958",
	}
	for in, want := range ok {
		got, err := normalizePhone(in)
		if err != nil || got != want {
			t.Errorf("normalizePhone(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "abc", "12345", "+0123456789", "0803000000", "+12345678901234567", "user_demo_1"} {
		if got, err := normalizePhone(in); err == nil {
			t.Errorf("normalizePhone(%q) = %q, want error", in, got)
		}
	}
}
