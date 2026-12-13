package main

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func uniquePhone() string {
	return fmt.Sprintf("+23481%09d", time.Now().UnixNano()%1_000_000_000)
}

func TestOTPCooldownAndHourlyLimits(t *testing.T) {
	s := testStore(t)
	oldCooldown, oldPhone, oldIP := otpCooldown, otpPhoneHourlyLimit, otpIPHourlyLimit
	t.Cleanup(func() { otpCooldown, otpPhoneHourlyLimit, otpIPHourlyLimit = oldCooldown, oldPhone, oldIP })

	phone, ip := uniquePhone(), "ip-"+randomHex(4)
	otpCooldown, otpPhoneHourlyLimit, otpIPHourlyLimit = time.Minute, 5, 30
	if _, err := s.CreateOTP(phone, ip); err != nil {
		t.Fatal(err)
	}
	var rl *rateLimitError
	if _, err := s.CreateOTP(phone, ip); !errors.As(err, &rl) || rl.retryAfter <= 0 {
		t.Fatalf("second request inside cooldown: want rate limit, got %v", err)
	}

	otpCooldown = 0
	for i := 2; i <= 5; i++ {
		if _, err := s.CreateOTP(phone, ip); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, err := s.CreateOTP(phone, ip); !errors.As(err, &rl) {
		t.Fatalf("6th request in an hour: want rate limit, got %v", err)
	}

	otpIPHourlyLimit = 7 // 5 used above
	if _, err := s.CreateOTP(uniquePhone(), ip); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateOTP(uniquePhone(), ip); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateOTP(uniquePhone(), ip); !errors.As(err, &rl) {
		t.Fatalf("per-IP limit: want rate limit, got %v", err)
	}
}

func TestOTPVerifyIsSingleUseAndCapsFailures(t *testing.T) {
	s := testStore(t)
	oldCooldown, oldFailed := otpCooldown, otpFailedHourlyLimit
	t.Cleanup(func() { otpCooldown, otpFailedHourlyLimit = oldCooldown, oldFailed })
	otpCooldown, otpFailedHourlyLimit = 0, 10

	phone := uniquePhone()
	code, err := s.CreateOTP(phone, "ip-"+randomHex(4))
	if err != nil {
		t.Fatal(err)
	}
	if uid, err := s.VerifyOTP(phone, code); err != nil || uid != phone {
		t.Fatalf("verify: uid=%q err=%v", uid, err)
	}
	if _, err := s.VerifyOTP(phone, code); !errors.Is(err, errOTPInvalid) {
		t.Fatalf("replay: want errOTPInvalid, got %v", err)
	}

	// Rotate codes while guessing: the per-phone failure cap still bites.
	phone = uniquePhone()
	fails := 0
	for round := 0; round < 3; round++ {
		if _, err := s.CreateOTP(phone, "ip-"+randomHex(4)); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5; i++ {
			_, err := s.VerifyOTP(phone, "000000")
			var rl *rateLimitError
			if errors.As(err, &rl) {
				if fails < 10 {
					t.Fatalf("rate limited after only %d failures", fails)
				}
				return
			}
			fails++
		}
	}
	t.Fatalf("made %d failed attempts without hitting the per-phone cap", fails)
}

func TestTokenRevocation(t *testing.T) {
	s := testStore(t)
	user := "test_user_" + randomHex(6)
	if _, err := s.db.Exec(`INSERT INTO users (id, country_code) VALUES ($1, 'NGA')`, user); err != nil {
		t.Fatal(err)
	}
	a := newClaims(user, time.Hour, 0)
	b := newClaims(user, time.Hour, 0)
	if r, err := s.TokenRevoked(&a); err != nil || r {
		t.Fatalf("fresh token revoked=%v err=%v", r, err)
	}
	if err := s.RevokeToken(&a); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.TokenRevoked(&a); !r {
		t.Fatal("logged-out token still active")
	}
	if r, _ := s.TokenRevoked(&b); r {
		t.Fatal("logout revoked a different token")
	}
	if err := s.RevokeAllTokens(user); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.TokenRevoked(&b); !r {
		t.Fatal("logout-all left an older token active")
	}
	later := b
	later.IssuedAt = time.Now().Add(2 * time.Second).Unix()
	if r, _ := s.TokenRevoked(&later); r {
		t.Fatal("token issued after logout-all is revoked")
	}
}

func TestEnterpriseKeyIsStoredHashed(t *testing.T) {
	s := testStore(t)
	ent := mustRegisterEnterprise(t, s, "Hash Co")
	var hash, prefix string
	if err := s.db.QueryRow(`SELECT api_key_hash, api_key_prefix FROM enterprise_clients WHERE id = $1`, ent.ID).Scan(&hash, &prefix); err != nil {
		t.Fatal(err)
	}
	if hash != hashAPIKey(ent.APIKey) || hash == ent.APIKey || prefix != ent.APIKey[:apiKeyPrefixLen] {
		t.Fatalf("unexpected stored key material: hash=%q prefix=%q", hash, prefix)
	}
	if id, ok := s.EnterpriseIDForAPIKey(ent.APIKey); !ok || id != ent.ID {
		t.Fatal("key lookup by hash failed")
	}
	if _, ok := s.EnterpriseIDForAPIKey(hash); ok {
		t.Fatal("the stored hash itself must not work as a key")
	}
	got, _ := s.GetEnterpriseClient(ent.ID)
	if got.APIKey != "" {
		t.Fatal("GetEnterpriseClient exposes a key")
	}
}

func TestEnterpriseSignupLimitPerIP(t *testing.T) {
	s := testStore(t)
	old := signupIPHourlyLimit
	t.Cleanup(func() { signupIPHourlyLimit = old })
	signupIPHourlyLimit = 2
	ip := "ip-" + randomHex(4)
	for i := 0; i < 2; i++ {
		if _, err := s.RegisterEnterpriseClient("Co", "x", ip); err != nil {
			t.Fatal(err)
		}
	}
	var rl *rateLimitError
	if _, err := s.RegisterEnterpriseClient("Co", "x", ip); !errors.As(err, &rl) {
		t.Fatalf("want rate limit, got %v", err)
	}
}
