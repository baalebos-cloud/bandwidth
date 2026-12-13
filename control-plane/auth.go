package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// ---------------------------------------------------------------------
// HS256 user tokens (a standard header.payload.signature JWT, hand-rolled
// to keep this small, auditable piece of crypto-adjacent code free of
// dependencies). Verified independently by the payout engine with the
// same AUTH_SECRET.
//
// Claims: iss, aud, sub/user_id, iat, exp, jti and orig_iat (the original
// login time, which bounds how long /v1/auth/refresh can extend a login).
// Revocation is server-side: a jti in revoked_tokens (logout) or an iat
// before users.tokens_valid_after (sign out everywhere).
// ---------------------------------------------------------------------

var authSecret = []byte(envOr("AUTH_SECRET", "DEMO-ONLY-INSECURE-SECRET-CHANGE-ME"))

const (
	tokenIssuer   = "bandwidth-control-plane"
	tokenAudience = "bandwidth-user"
)

var (
	userTokenTTL  = mustParseDuration("USER_TOKEN_TTL", "12h")
	maxSessionAge = mustParseDuration("USER_MAX_SESSION_AGE", "720h") // 30 days
)

func mustParseDuration(name, def string) time.Duration {
	d, err := time.ParseDuration(envOr(name, def))
	if err != nil || d <= 0 {
		panic(fmt.Sprintf("%s must be a positive duration such as 12h, got %q", name, os.Getenv(name)))
	}
	return d
}

// warnDemoSecrets keeps the original loud startup warning for every
// secret that fell back to its DEMO-ONLY-INSECURE value. Outside
// APP_ENV=dev, mustValidateConfig has already refused to start by now.
func warnDemoSecrets() {
	for _, name := range []string{"AUTH_SECRET", "INTERNAL_SERVICE_KEY"} {
		if os.Getenv(name) == "" {
			fmt.Printf("WARNING: %s not set — using a hardcoded DEMO-ONLY-INSECURE value.\n", name)
			fmt.Println("This is fine for local testing and MUST be set to a real random value before this leaves localhost.")
		}
	}
}

type tokenClaims struct {
	Issuer   string `json:"iss"`
	Audience string `json:"aud"`
	Subject  string `json:"sub"`
	UserID   string `json:"user_id"` // same as sub; kept for existing verifiers
	IssuedAt int64  `json:"iat"`
	Exp      int64  `json:"exp"`
	JTI      string `json:"jti"`
	OrigIat  int64  `json:"orig_iat"`
}

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

const tokenHeader = `{"alg":"HS256","typ":"JWT"}`

func signToken(c tokenClaims) string {
	header := b64url([]byte(tokenHeader))
	payload, _ := json.Marshal(c)
	signingInput := header + "." + b64url(payload)
	mac := hmac.New(sha256.New, authSecret)
	mac.Write([]byte(signingInput))
	return signingInput + "." + b64url(mac.Sum(nil))
}

func newClaims(userID string, ttl time.Duration, origIat int64) tokenClaims {
	now := time.Now()
	if origIat == 0 {
		origIat = now.Unix()
	}
	return tokenClaims{
		Issuer: tokenIssuer, Audience: tokenAudience, Subject: userID, UserID: userID,
		IssuedAt: now.Unix(), Exp: now.Add(ttl).Unix(), JTI: randomHex(16), OrigIat: origIat,
	}
}

func generateUserToken(userID string, ttl time.Duration) string {
	return signToken(newClaims(userID, ttl, 0))
}

// parseUserToken checks the header, signature, issuer, audience and expiry
// and returns the claims. It does NOT check revocation (that needs the
// database; see Store.TokenRevoked).
func parseUserToken(token string) (*tokenClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("malformed header")
	}
	var header struct{ Alg, Typ string }
	if err := json.Unmarshal(headerBytes, &header); err != nil || header.Alg != "HS256" {
		return nil, errors.New("unsupported token algorithm")
	}
	mac := hmac.New(sha256.New, authSecret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if subtle.ConstantTimeCompare([]byte(b64url(mac.Sum(nil))), []byte(parts[2])) != 1 {
		return nil, errors.New("invalid signature")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("malformed payload")
	}
	var c tokenClaims
	if err := json.Unmarshal(payloadBytes, &c); err != nil {
		return nil, errors.New("malformed claims")
	}
	switch {
	case c.Issuer != tokenIssuer || c.Audience != tokenAudience:
		return nil, errors.New("wrong issuer or audience")
	case c.Subject == "" || c.UserID != c.Subject || c.JTI == "" || c.IssuedAt == 0:
		return nil, errors.New("incomplete claims")
	case time.Now().Unix() > c.Exp:
		return nil, errors.New("token expired")
	}
	return &c, nil
}

// validateUserToken returns the user id of a structurally valid token.
func validateUserToken(token string) (string, error) {
	c, err := parseUserToken(token)
	if err != nil {
		return "", err
	}
	return c.Subject, nil
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(h, "Bearer ")
}

// ---------------------------------------------------------------------
// Middleware
// ---------------------------------------------------------------------

// authenticateUser parses the bearer token and checks revocation.
func authenticateUser(r *http.Request) (*tokenClaims, error) {
	token := bearerToken(r)
	if token == "" {
		return nil, errors.New("missing bearer token")
	}
	c, err := parseUserToken(token)
	if err != nil {
		return nil, err
	}
	revoked, err := store.TokenRevoked(c)
	if err != nil {
		return nil, errors.New("could not verify token status")
	}
	if revoked {
		return nil, errors.New("token revoked")
	}
	return c, nil
}

// requireUserAuth validates a user's Bearer token (issued via the OTP
// login flow) and makes the user id available to the handler.
func requireUserAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := authenticateUser(r)
		if err != nil {
			writeJSON(w, 401, map[string]string{"error": "invalid or expired token: " + err.Error()})
			return
		}
		r.Header.Set("X-Authenticated-User-ID", c.Subject) // overwrites any client-supplied value
		next(w, r)
	}
}

var adminAPIKey = envOr("ADMIN_API_KEY", "")

// requireAdminAuth protects ops-only endpoints (KYB approval, node/session
// listing). Fails closed if ADMIN_API_KEY was never configured — an
// unset admin key means NO admin access, not open admin access.
func requireAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if adminAPIKey == "" {
			writeJSON(w, 503, map[string]string{"error": "admin auth not configured on this server (ADMIN_API_KEY unset)"})
			return
		}
		key := bearerToken(r)
		if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(adminAPIKey)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "invalid admin key"})
			return
		}
		next(w, r)
	}
}

// requireEnterpriseAuth validates an enterprise client's own API key and
// resolves it to that enterprise's id — the caller can no longer just
// state an EnterpriseClientID in the request body and have it trusted.
func requireEnterpriseAuth(store *Store, next func(w http.ResponseWriter, r *http.Request, enterpriseID string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := bearerToken(r)
		if key == "" {
			writeJSON(w, 401, map[string]string{"error": "missing bearer token (enterprise API key)"})
			return
		}
		enterpriseID, ok := store.EnterpriseIDForAPIKey(key)
		if !ok {
			writeJSON(w, 401, map[string]string{"error": "invalid API key"})
			return
		}
		next(w, r, enterpriseID)
	}
}

// ---------------------------------------------------------------------
// OTP login flow
// ---------------------------------------------------------------------

func generateOTPCode() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1000000))
	return fmt.Sprintf("%06d", n.Int64())
}

// hashOTP is keyed with AUTH_SECRET, so a leaked otp_requests table can't
// be brute-forced offline (a plain hash of a 6-digit code takes a
// millisecond to reverse).
func hashOTP(phone, code string) string {
	mac := hmac.New(sha256.New, authSecret)
	mac.Write([]byte("otp:" + phone + ":" + code))
	return b64url(mac.Sum(nil))
}

var (
	e164Pattern     = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	ngLocalPattern  = regexp.MustCompile(`^0[789][01][0-9]{8}$`)
	phoneSeparators = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")
)

// normalizePhone returns the E.164 form of a phone number, so that
// "0803 000 0000" and "+2348030000000" are the same login. Nigerian local
// numbers (the pilot market) are converted; anything else must already be
// in international format.
func normalizePhone(raw string) (string, error) {
	p := phoneSeparators.Replace(strings.TrimSpace(raw))
	if strings.HasPrefix(p, "00") {
		p = "+" + p[2:]
	}
	if ngLocalPattern.MatchString(p) {
		p = "+234" + p[1:]
	}
	if !e164Pattern.MatchString(p) {
		return "", errors.New("phone number must be in international format, e.g. +2348030000000")
	}
	return p, nil
}

var trustProxyHeaders = envOr("TRUST_PROXY_HEADERS", "false") == "true"

// clientIP is the address rate limits are keyed on. X-Forwarded-For is
// only honoured when TRUST_PROXY_HEADERS=true (i.e. behind a proxy you
// control), because otherwise any client can forge it.
func clientIP(r *http.Request) string {
	if trustProxyHeaders {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			return strings.TrimSpace(strings.Split(fwd, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------------------------------------------------------------------
// Internal service-to-service auth — for calls the gateway and the
// payout-engine make to the control plane (session validate/finalize,
// payouts, token introspection).
// ---------------------------------------------------------------------

var internalServiceKey = envOr("INTERNAL_SERVICE_KEY", "DEMO-ONLY-INSECURE-INTERNAL-KEY-CHANGE-ME")

func requireInternalService(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := bearerToken(r)
		if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(internalServiceKey)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "invalid internal service key"})
			return
		}
		next(w, r)
	}
}
