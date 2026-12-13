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
