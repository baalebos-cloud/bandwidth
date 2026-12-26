package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------
// Phase 2 security store methods: hashed enterprise API keys, OTP abuse
// limits and user-token revocation.
// ---------------------------------------------------------------------

// rateLimitError is returned when a caller exceeds an abuse limit. The
// handler maps it to 429 with a Retry-After header.
type rateLimitError struct {
	msg        string
	retryAfter time.Duration
}

func (e *rateLimitError) Error() string { return e.msg }

func envInt(name string, def int) int {
	v := strings.TrimSpace(envOr(name, ""))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		panic(fmt.Sprintf("%s must be a non-negative integer, got %q", name, v))
	}
	return n
}

var (
	otpCooldown          = time.Duration(envInt("OTP_COOLDOWN_SECONDS", 60)) * time.Second
	otpPhoneHourlyLimit  = envInt("OTP_PHONE_HOURLY_LIMIT", 5)
	otpIPHourlyLimit     = envInt("OTP_IP_HOURLY_LIMIT", 30)
	otpFailedHourlyLimit = envInt("OTP_FAILED_ATTEMPTS_HOURLY_LIMIT", 10)
	signupIPHourlyLimit  = envInt("ENTERPRISE_SIGNUP_HOURLY_LIMIT", 10)
)

const (
	maxCompanyNameLen = 200
	maxUseCaseLen     = 2000
	apiKeyPrefixLen   = 12
)

// hashAPIKey is a plain SHA-256: enterprise keys are 128 random bits, so
// (unlike a 6-digit OTP) they cannot be brute-forced from the hash.
func hashAPIKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

var errValidation = errors.New("validation failed")

func validateEnterpriseInput(name, useCase string) error {
	name, useCase = strings.TrimSpace(name), strings.TrimSpace(useCase)
	switch {
	case name == "":
		return fmt.Errorf("%w: CompanyName is required", errValidation)
	case utf8.RuneCountInString(name) > maxCompanyNameLen:
		return fmt.Errorf("%w: CompanyName must be at most %d characters", errValidation, maxCompanyNameLen)
	case utf8.RuneCountInString(useCase) > maxUseCaseLen:
		return fmt.Errorf("%w: UseCase must be at most %d characters", errValidation, maxUseCaseLen)
	}
	return nil
}

// RegisterEnterpriseClient creates a pending enterprise client and returns
// it with the plaintext API key. That response is the only time the key
// exists outside the caller: only its hash is stored.
func (s *Store) RegisterEnterpriseClient(name, useCase, ip string) (*EnterpriseClient, error) {
	if err := validateEnterpriseInput(name, useCase); err != nil {
		return nil, err
	}
	if signupIPHourlyLimit > 0 {
		var n int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM enterprise_clients WHERE registered_ip = $1 AND created_at > now() - interval '1 hour'`,
			ip).Scan(&n); err != nil {
			return nil, err
		}
		if n >= signupIPHourlyLimit {
			return nil, &rateLimitError{"too many sign-ups from this address; try again later", time.Hour}
		}
	}
	c := &EnterpriseClient{
		CompanyName: strings.TrimSpace(name), DeclaredUseCase: strings.TrimSpace(useCase),
		KYBStatus: "pending", RateLimitGBDay: 5,
	}
	c.APIKey = "sk_test_" + randomHex(16)
	c.APIKeyPrefix = c.APIKey[:apiKeyPrefixLen]
	err := s.db.QueryRow(
		`INSERT INTO enterprise_clients
		   (company_name, kyb_status, declared_use_case, rate_limit_gb_daily, api_key_hash, api_key_prefix, registered_ip)
		 VALUES ($1, 'pending', $2, 5, $3, $4, $5)
		 RETURNING id, created_at`,
		c.CompanyName, c.DeclaredUseCase, hashAPIKey(c.APIKey), c.APIKeyPrefix, ip).Scan(&c.ID, &c.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("register enterprise: %w", err)
	}
	return c, nil
}

const enterpriseColumns = `id, company_name, kyb_status, declared_use_case, rate_limit_gb_daily,
	COALESCE(rejection_reason,''), COALESCE(api_key_prefix,''), created_at,
	GREATEST(0, (SELECT COALESCE(MAX(cp.balance_minor_units), 0)
	        + COALESCE(SUM(CASE WHEN l.direction='credit' THEN l.amount_minor_units ELSE -l.amount_minor_units END), 0)
	   FROM (SELECT 'ent:' || enterprise_clients.id AS account_id) a
	   LEFT JOIN account_checkpoints cp ON cp.account_id = a.account_id
	   LEFT JOIN ledger_entries l ON l.account_id = a.account_id AND l.id > COALESCE(cp.through_entry_id, 0))
	- ` + unbookedCost + `), ` + usedToday

func scanEnterprise(row interface{ Scan(...any) error }) (*EnterpriseClient, error) {
	c := &EnterpriseClient{}
	err := row.Scan(&c.ID, &c.CompanyName, &c.KYBStatus, &c.DeclaredUseCase, &c.RateLimitGBDay,
		&c.RejectionReason, &c.APIKeyPrefix, &c.CreatedAt, &c.CreditMinorUnits, &c.UsedTodayBytes)
	return c, err
}

func (s *Store) ListEnterpriseClients() []*EnterpriseClient {
	rows, err := s.db.Query(`SELECT ` + enterpriseColumns + ` FROM enterprise_clients ORDER BY created_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []*EnterpriseClient{}
	for rows.Next() {
		if c, err := scanEnterprise(rows); err == nil {
			out = append(out, c)
		}
	}
	return out
}

func (s *Store) GetEnterpriseClient(id string) (*EnterpriseClient, bool) {
	c, err := scanEnterprise(s.db.QueryRow(`SELECT `+enterpriseColumns+` FROM enterprise_clients WHERE id = $1`, id))
	if err != nil {
		return nil, false
	}
	return c, true
}

// EnterpriseIDForAPIKey resolves an API key to its owning enterprise
// client id, via the key's hash.
func (s *Store) EnterpriseIDForAPIKey(apiKey string) (string, bool) {
	var id string
	if err := s.db.QueryRow(`SELECT id FROM enterprise_clients WHERE api_key_hash = $1`, hashAPIKey(apiKey)).Scan(&id); err != nil {
		return "", false
	}
	return id, true
}

// ---------------------------------------------------------------------
// OTP
// ---------------------------------------------------------------------

// CreateOTP issues a one-time code for an (already normalised) phone
// number, after enforcing a per-phone cooldown, a per-phone hourly cap and
// a per-IP hourly cap. Returns the plain code only because no SMS
// provider is wired up yet; the handler exposes it only in APP_ENV=dev.
func (s *Store) CreateOTP(phone, ip string) (string, error) {
	var phoneHour int
	var lastAge sql.NullFloat64
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FILTER (WHERE created_at > now() - interval '1 hour'),
		        EXTRACT(EPOCH FROM now() - MAX(created_at))::float8
		   FROM otp_requests WHERE phone_number = $1`, phone).Scan(&phoneHour, &lastAge); err != nil {
		return "", err
	}
	if otpCooldown > 0 && lastAge.Valid && lastAge.Float64 < otpCooldown.Seconds() {
		wait := otpCooldown - time.Duration(lastAge.Float64*float64(time.Second))
		return "", &rateLimitError{"a code was sent to this number moments ago; wait before requesting another", wait}
	}
	if otpPhoneHourlyLimit > 0 && phoneHour >= otpPhoneHourlyLimit {
		return "", &rateLimitError{"too many codes requested for this number; try again later", time.Hour}
	}
	if otpIPHourlyLimit > 0 {
		var ipHour int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM otp_requests WHERE request_ip = $1 AND created_at > now() - interval '1 hour'`,
			ip).Scan(&ipHour); err != nil {
			return "", err
		}
		if ipHour >= otpIPHourlyLimit {
			return "", &rateLimitError{"too many codes requested from this address; try again later", time.Hour}
		}
	}
	code := generateOTPCode()
	if _, err := s.db.Exec(
		`INSERT INTO otp_requests (phone_number, code_hash, expires_at, request_ip)
		 VALUES ($1, $2, now() + interval '5 minutes', $3)`,
		phone, hashOTP(phone, code), ip); err != nil {
		return "", err
	}
	return code, nil
}

var errOTPInvalid = errors.New("otp invalid")

// VerifyOTP checks the most recent unconsumed code for a phone number. Each
// code allows 5 attempts, and each phone allows otpFailedHourlyLimit
// failed attempts per hour across all its codes, so rotating codes cannot
// be used to keep guessing. On success the code is consumed and the user
// is created if new.
func (s *Store) VerifyOTP(phone, code string) (string, error) {
	if otpFailedHourlyLimit > 0 {
		var failed int
		if err := s.db.QueryRow(
			`SELECT COALESCE(SUM(attempt_count),0) FROM otp_requests
			  WHERE phone_number = $1 AND created_at > now() - interval '1 hour'`, phone).Scan(&failed); err != nil {
			return "", err
		}
		if failed >= otpFailedHourlyLimit {
			return "", &rateLimitError{"too many failed attempts for this number; try again later", time.Hour}
		}
	}
	var id int64
	var codeHash string
	var attempts int
	err := s.db.QueryRow(
		`SELECT id, code_hash, attempt_count FROM otp_requests
		 WHERE phone_number = $1 AND consumed_at IS NULL AND expires_at > now()
		 ORDER BY created_at DESC LIMIT 1`, phone).Scan(&id, &codeHash, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: no active code for this number; request a new one", errOTPInvalid)
	}
	if err != nil {
		return "", err
	}
	if attempts >= 5 {
		return "", fmt.Errorf("%w: too many attempts; request a new code", errOTPInvalid)
	}
	if !hmacEqual(codeHash, hashOTP(phone, code)) {
		s.db.Exec(`UPDATE otp_requests SET attempt_count = attempt_count + 1 WHERE id = $1`, id)
		return "", fmt.Errorf("%w: incorrect code", errOTPInvalid)
	}
	// Consume atomically so two concurrent verifications of the same code
	// cannot both succeed.
	res, err := s.db.Exec(`UPDATE otp_requests SET consumed_at = now() WHERE id = $1 AND consumed_at IS NULL`, id)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", fmt.Errorf("%w: code already used", errOTPInvalid)
	}
	// The user id is still the (normalised) phone number. Opaque user ids
	// are planned for Phase 3.
	if _, err := s.db.Exec(
		`INSERT INTO users (id, phone_number, country_code, status) VALUES ($1, $2, 'NGA', 'active')
		 ON CONFLICT (id) DO NOTHING`, phone, phone); err != nil {
		return "", err
	}
	return phone, nil
}

// ---------------------------------------------------------------------
// Token revocation
// ---------------------------------------------------------------------

// TokenRevoked reports whether a token was logged out (its jti is in
// revoked_tokens) or issued before the user's last "sign out everywhere".
func (s *Store) TokenRevoked(c *tokenClaims) (bool, error) {
	var revoked bool
	err := s.db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM revoked_tokens WHERE jti = $1)
		     OR EXISTS (SELECT 1 FROM users
		                 WHERE id = $2 AND tokens_valid_after IS NOT NULL
		                   AND $3 <= EXTRACT(EPOCH FROM tokens_valid_after)::bigint)`,
		c.JTI, c.Subject, c.IssuedAt).Scan(&revoked)
	return revoked, err
}

// RevokeToken logs out a single token. Expired rows are pruned on the way.
func (s *Store) RevokeToken(c *tokenClaims) error {
	if _, err := s.db.Exec(`DELETE FROM revoked_tokens WHERE expires_at < now()`); err != nil {
		return err
	}
	_, err := s.db.Exec(
		`INSERT INTO revoked_tokens (jti, user_id, expires_at) VALUES ($1, $2, to_timestamp($3))
		 ON CONFLICT (jti) DO NOTHING`, c.JTI, c.Subject, c.Exp)
	return err
}

// RevokeAllTokens invalidates every token the user holds now.
func (s *Store) RevokeAllTokens(userID string) error {
	_, err := s.db.Exec(`UPDATE users SET tokens_valid_after = now() WHERE id = $1`, userID)
	return err
}
