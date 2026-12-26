package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// store is initialised in main (not at package load) so that subcommands
// such as `migrate` and the unit tests don't need a live database.
var store *Store

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			os.Exit(runMigrateCommand(os.Args[2:]))
		case "reconcile":
			os.Exit(runReconcileCommand())
		}
	}
	mustValidateConfig()
	warnDemoSecrets()
	if err := checkPrices(customerPriceMinorPerGiB, earningRateMinorPerGiB); err != nil {
		log.Fatalf("FATAL: %v", err)
	}
	if os.Getenv("CUSTOMER_PRICE_MINOR_PER_GIB") == "" {
		log.Printf("WARNING: CUSTOMER_PRICE_MINOR_PER_GIB not set: customers are charged the placeholder of %d kobo per GiB", customerPriceMinorPerGiB)
	}
	store = NewStore()

	mux := http.NewServeMux()

	// Go 1.22 method patterns: a wrong method gets 405 from the mux itself.

	// --- Liveness/readiness (no auth; reveals nothing but up/down) ---
	mux.HandleFunc("GET /healthz", handleHealth)

	// --- User auth (OTP login, refresh, logout) ---
	mux.HandleFunc("POST /v1/auth/request-otp", handleRequestOTP)
	mux.HandleFunc("POST /v1/auth/verify-otp", handleVerifyOTP)
	mux.HandleFunc("POST /v1/auth/refresh", handleRefreshToken)
	mux.HandleFunc("POST /v1/auth/logout", handleLogout)
	mux.HandleFunc("POST /v1/auth/logout-all", requireUserAuth(handleLogoutAll))

	// --- User-authenticated endpoints (Bearer: user token from verify-otp) ---
	mux.HandleFunc("POST /v1/nodes/register", requireUserAuth(handleRegisterNode))
	mux.HandleFunc("GET /v1/wallet/{id}", requireUserAuth(handleWallet))
	mux.HandleFunc("GET /v1/ledger/history/{id}", requireUserAuth(handleLedgerHistory))

	// --- Enterprise self-serve (no auth — registering IS how you get a key;
	//     rate limited per IP) ---
	mux.HandleFunc("POST /v1/enterprise/register", handleRegisterEnterprise)

	// --- Enterprise-authenticated (Bearer: that enterprise's own API key) ---
	mux.HandleFunc("GET /v1/enterprise/whoami", requireEnterpriseAuth(store, handleEnterpriseWhoAmI))
	mux.HandleFunc("GET /v1/sessions/mine", requireEnterpriseAuth(store, handleListMySessions))
	mux.HandleFunc("GET /v1/enterprise/topups", requireEnterpriseAuth(store, handleListMyTopUps))

	// --- Admin-authenticated (Bearer: ADMIN_API_KEY) ---
	mux.HandleFunc("GET /v1/nodes", requireAdminAuth(handleListNodes))
	mux.HandleFunc("POST /v1/enterprise/approve", requireAdminAuth(handleApproveEnterprise))
	mux.HandleFunc("POST /v1/enterprise/reject", requireAdminAuth(handleRejectEnterprise))
	mux.HandleFunc("GET /v1/enterprise", requireAdminAuth(handleListEnterprise))
	mux.HandleFunc("GET /v1/sessions/list", requireAdminAuth(handleListSessions))
	mux.HandleFunc("GET /v1/admin/reconciliation", requireAdminAuth(handleReconciliation))

	mux.HandleFunc("POST /v1/admin/enterprise/{id}/topup", requireAdminAuth(handleTopUp))
	mux.HandleFunc("GET /v1/admin/topups", requireAdminAuth(handleListTopUps))

	mux.HandleFunc("GET /v1/admin/egress-denylist", requireAdminAuth(handleListDeniedDomains))
	mux.HandleFunc("POST /v1/admin/egress-denylist", requireAdminAuth(handleAddDeniedDomain))
	mux.HandleFunc("POST /v1/admin/egress-denylist/remove", requireAdminAuth(handleRemoveDeniedDomain))

	// --- Session creation: enterprise-authenticated, resolves enterprise
	//     id from the API key itself rather than trusting a body field ---
	mux.HandleFunc("POST /v1/sessions", requireEnterpriseAuth(store, handleCreateSession))

	// --- Internal service-to-service (Bearer: INTERNAL_SERVICE_KEY) ---
	mux.HandleFunc("POST /v1/sessions/validate", requireInternalService(handleValidateSession)) // legacy; the relay claims its sessions in relay/sessions
	mux.HandleFunc("POST /v1/sessions/finalize", requireInternalService(handleFinalizeSession)) // legacy; the relay ends its sessions in relay/usage
	mux.HandleFunc("POST /v1/internal/nodes/authenticate", requireInternalService(handleAuthenticateNode))
	mux.HandleFunc("POST /v1/internal/nodes/heartbeat", requireInternalService(handleNodeHeartbeat))
	mux.HandleFunc("POST /v1/internal/relay/authorize", requireInternalService(handleRelayAuthorize))
	mux.HandleFunc("POST /v1/internal/relay/sessions", requireInternalService(handleOpenRelaySession))
	mux.HandleFunc("POST /v1/internal/relay/usage", requireInternalService(handleRelayUsage))
	mux.HandleFunc("GET /v1/internal/egress-policy", requireInternalService(handleEgressPolicy))
	mux.HandleFunc("POST /v1/ledger/reserve", requireInternalService(handleLedgerReserve)) // legacy
	mux.HandleFunc("POST /v1/ledger/reverse", requireInternalService(handleLedgerReverse)) // legacy; payouts now use the endpoints below
	mux.HandleFunc("GET /v1/internal/payouts", requireInternalService(handleInternalListPayouts))
	mux.HandleFunc("POST /v1/internal/payouts/create", requireInternalService(handleInternalCreatePayout))
	mux.HandleFunc("POST /v1/internal/payouts/transition", requireInternalService(handleInternalTransitionPayout))
	mux.HandleFunc("POST /v1/internal/auth/introspect", requireInternalService(handleIntrospect)) // called by the payout engine

	if adminAPIKey == "" {
		log.Println("NOTE: ADMIN_API_KEY not set — admin endpoints (KYB approval, node/session listing) are unreachable, not open. Set it to enable them.")
	}
	srv := &http.Server{
		Addr:              envOr("CONTROL_PLANE_LISTEN_ADDR", ":8080"),
		Handler:           withRecover(withSecurityHeaders(withCORS(withBodyLimit(mux)))),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	log.Printf("control-plane listening on %s", srv.Addr)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go store.runWorker(ctx)
	if err := serveUntil(ctx, srv, 25*time.Second); err != nil {
		log.Fatal(err)
	}
	log.Print("control-plane stopped")
}

// serveUntil serves until ctx ends, then stops accepting and gives requests
// already in flight up to grace to finish.
func serveUntil(ctx context.Context, srv *http.Server, grace time.Duration) error {
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Print("shutting down: finishing requests in flight")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := store.db.PingContext(ctx); err != nil {
		writeJSON(w, 503, map[string]string{"status": "unavailable", "database": "down"})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func handleReconciliation(w http.ResponseWriter, r *http.Request) {
	report, err := runReconciliation(store.db)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, report)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// ---------------------------------------------------------------------
// Auth handlers
// ---------------------------------------------------------------------

func handleRequestOTP(w http.ResponseWriter, r *http.Request) {
	var req struct{ PhoneNumber string }
	if err := decodeJSON(r, &req); err != nil || req.PhoneNumber == "" {
		writeJSON(w, 400, map[string]string{"error": "PhoneNumber required"})
		return
	}
	phone, err := normalizePhone(req.PhoneNumber)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	code, err := store.CreateOTP(phone, clientIP(r))
	if writeRateLimited(w, err) {
		return
	}
	if err != nil {
		log.Printf("create otp failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "could not issue code"})
		return
	}
	// No SMS provider is wired up yet (Twilio is planned for Phase 3). Only
	// in APP_ENV=dev is the code returned in the response (and logged) so
	// the demo and the test suites can log in. In every other environment
	// the code is neither returned nor logged, so login is impossible until
	// SMS delivery exists: that is deliberate, not a bug.
	if isDevEnv() {
		log.Printf("OTP for %s: %s (APP_ENV=dev only; no real SMS delivery)", phone, code)
		writeJSON(w, 200, map[string]string{"status": "sent", "code_for_demo_only": code})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "sent"})
}

func handleVerifyOTP(w http.ResponseWriter, r *http.Request) {
	var req struct{ PhoneNumber, Code string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	phone, err := normalizePhone(req.PhoneNumber)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	userID, err := store.VerifyOTP(phone, req.Code)
	if writeRateLimited(w, err) {
		return
	}
	if errors.Is(err, errOTPInvalid) {
		writeJSON(w, 401, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		log.Printf("verify otp failed: %v", err)
		writeJSON(w, 500, map[string]string{"error": "could not verify code"})
		return
	}
	writeJSON(w, 200, tokenResponse(newClaims(userID, userTokenTTL, 0)))
}

func tokenResponse(c tokenClaims) map[string]any {
	return map[string]any{"token": signToken(c), "user_id": c.Subject, "expires_at": c.Exp}
}

// handleRefreshToken swaps a valid, unrevoked token for a fresh one and
// revokes the old one. The original login time is carried over, so a
// login can be extended only up to USER_MAX_SESSION_AGE.
func handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	c, err := authenticateUser(r)
	if err != nil {
		writeJSON(w, 401, map[string]string{"error": "invalid or expired token: " + err.Error()})
		return
	}
	if time.Since(time.Unix(c.OrigIat, 0)) > maxSessionAge {
		writeJSON(w, 401, map[string]string{"error": "login too old; sign in again"})
		return
	}
	if err := store.RevokeToken(c); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not refresh token"})
		return
	}
	writeJSON(w, 200, tokenResponse(newClaims(c.Subject, userTokenTTL, c.OrigIat)))
}

// handleLogout revokes the presented token. It is idempotent: an already
// revoked or expired token still gets 200, so clients can always log out.
func handleLogout(w http.ResponseWriter, r *http.Request) {
	c, err := parseUserToken(bearerToken(r))
	if err == nil {
		if err := store.RevokeToken(c); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not log out"})
			return
		}
	}
	writeJSON(w, 200, map[string]string{"status": "logged_out"})
}

func handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	if err := store.RevokeAllTokens(r.Header.Get("X-Authenticated-User-ID")); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not log out"})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "logged_out_everywhere"})
}

// handleIntrospect lets other services (the payout engine) check that a
// user token is valid AND not revoked, which they cannot do from the
// signature alone.
func handleIntrospect(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token string }
	if err := decodeJSON(r, &req); err != nil || req.Token == "" {
		writeJSON(w, 400, map[string]string{"error": "Token required"})
		return
	}
	c, err := parseUserToken(req.Token)
	if err != nil {
		writeJSON(w, 200, map[string]any{"active": false, "reason": err.Error()})
		return
	}
	revoked, err := store.TokenRevoked(c)
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": "could not verify token status"})
		return
	}
	if revoked {
		writeJSON(w, 200, map[string]any{"active": false, "reason": "token revoked"})
		return
	}
	writeJSON(w, 200, map[string]any{"active": true, "user_id": c.Subject, "exp": c.Exp})
}

func handleEnterpriseWhoAmI(w http.ResponseWriter, r *http.Request, enterpriseID string) {
	c, ok := store.GetEnterpriseClient(enterpriseID)
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, 200, c)
}

// writeRateLimited answers 429 with Retry-After when err is a rate limit.
func writeRateLimited(w http.ResponseWriter, err error) bool {
	var rl *rateLimitError
	if !errors.As(err, &rl) {
		return false
	}
	secs := int(rl.retryAfter.Seconds())
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeJSON(w, 429, map[string]string{"error": rl.msg})
	return true
}

// ---------------------------------------------------------------------
// Node / wallet / ledger (user-authenticated)
// ---------------------------------------------------------------------

func handleRegisterNode(w http.ResponseWriter, r *http.Request) {
	authedUserID := r.Header.Get("X-Authenticated-User-ID")
	var req struct{ DeviceFingerprint, PublicKey string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	// UserID comes from the verified token now, never from the request
	// body — a caller can no longer register a node "as" someone else.
	if strings.TrimSpace(req.DeviceFingerprint) == "" || len(req.DeviceFingerprint) > 256 {
		writeJSON(w, 400, map[string]string{"error": "DeviceFingerprint required (at most 256 characters)"})
		return
	}
	if req.PublicKey != "" && !validPublicKey(req.PublicKey) {
		writeJSON(w, 400, map[string]string{"error": "PublicKey must be a base64-encoded 32-byte Ed25519 public key"})
		return
	}
	n, err := store.RegisterNode(authedUserID, req.DeviceFingerprint, req.PublicKey)
	if err != nil {
		log.Printf("%v", err)
		writeJSON(w, 500, map[string]string{"error": "could not register node"})
		return
	}
	writeJSON(w, 201, n)
}

func handleWallet(w http.ResponseWriter, r *http.Request) {
	authedUserID := r.Header.Get("X-Authenticated-User-ID")
	pathUserID := r.PathValue("id")
	if pathUserID != authedUserID {
		writeJSON(w, 403, map[string]string{"error": "cannot view another user's wallet"})
		return
	}
	bal, err := store.AccountBalance(authedUserID)
	if err != nil {
		// Never show a wallet as empty because the database is struggling.
		log.Printf("wallet balance failed: %v", err)
		writeJSON(w, 503, map[string]string{"error": "balance temporarily unavailable"})
		return
	}
	pending, err := store.PendingEarnings(authedUserID)
	if err != nil {
		log.Printf("pending earnings failed: %v", err)
		writeJSON(w, 503, map[string]string{"error": "balance temporarily unavailable"})
		return
	}
	writeJSON(w, 200, map[string]any{"user_id": authedUserID, "balance_minor_units": bal, "pending_minor_units": pending, "currency": "NGN"})
}

func handleLedgerHistory(w http.ResponseWriter, r *http.Request) {
	authedUserID := r.Header.Get("X-Authenticated-User-ID")
	pathAccountID := r.PathValue("id")
	if pathAccountID != authedUserID {
		writeJSON(w, 403, map[string]string{"error": "cannot view another user's ledger history"})
		return
	}
	writeJSON(w, 200, store.LedgerHistory(authedUserID))
}

// ---------------------------------------------------------------------
// Enterprise
// ---------------------------------------------------------------------

func handleRegisterEnterprise(w http.ResponseWriter, r *http.Request) {
	var req struct{ CompanyName, UseCase string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	c, err := store.RegisterEnterpriseClient(req.CompanyName, req.UseCase, clientIP(r))
	if writeRateLimited(w, err) {
		return
	}
	if errors.Is(err, errValidation) {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		log.Printf("%v", err)
		writeJSON(w, 500, map[string]string{"error": "could not register"})
		return
	}
	writeJSON(w, 201, c) // includes the API key: this response is the only time it exists in the clear
}

func handleApproveEnterprise(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := store.ApproveEnterpriseClient(req.ID); err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "approved"})
}

func handleRejectEnterprise(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID, Reason string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := store.RejectEnterpriseClient(req.ID, req.Reason); err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "rejected"})
}

func handleListEnterprise(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, store.ListEnterpriseClients())
}

func handleListNodes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, store.ListNodes())
}

func handleListSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, store.ListSessions())
}

func handleListMySessions(w http.ResponseWriter, r *http.Request, enterpriseID string) {
	writeJSON(w, 200, store.ListSessionsForEnterprise(enterpriseID))
}

// ---------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------

func handleCreateSession(w http.ResponseWriter, r *http.Request, enterpriseID string) {
	var req struct{ NodeID string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	// enterpriseID came from the verified API key, not the request body —
	// an enterprise client can no longer create sessions "as" a different,
	// possibly-unapproved enterprise client just by naming its id.
	sess, err := store.CreateSession(req.NodeID, enterpriseID)
	if err != nil {
		writeJSON(w, 403, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 201, map[string]string{
		"session_id": sess.SessionID,
		"token":      sess.RawToken(),
	})
}

func handleValidateSession(w http.ResponseWriter, r *http.Request) {
	var req struct{ SessionID, Token string }
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	// Validating also claims the session for this one gateway connection.
	valid := store.ClaimSession(req.SessionID, req.Token)
	writeJSON(w, 200, map[string]bool{"valid": valid})
}

func handleFinalizeSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID             string
		GatewayConfirmedBytes uint64
		ClientReportedBytes   uint64
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	err := store.FinalizeSession(req.SessionID, req.GatewayConfirmedBytes, req.ClientReportedBytes)
	switch {
	case errors.Is(err, errUnknownSession):
		writeJSON(w, 404, map[string]string{"error": err.Error()})
	case errors.Is(err, errValidation):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, errSessionAlreadyFinalized):
		// Idempotent: a retried finalize is acknowledged and counts nothing.
		writeJSON(w, 409, map[string]string{"status": "already_finalized"})
	case err != nil:
		log.Printf("finalize %s failed: %v", req.SessionID, err)
		writeJSON(w, 500, map[string]string{"error": "finalize failed"})
	default:
		writeJSON(w, 200, map[string]string{"status": "finalized"})
	}
}

// ---------------------------------------------------------------------
// Ledger (internal-service-authenticated — called by the payout engine)
// ---------------------------------------------------------------------

func handleLedgerReserve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID      string
		Amount      int64
		ReferenceID string
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := store.ReserveForPayout(req.UserID, req.Amount, req.ReferenceID); err != nil {
		switch {
		case errors.Is(err, errInsufficientBalance):
			writeJSON(w, 402, map[string]string{"error": err.Error()}) // 402 Payment Required
		case errors.Is(err, errDuplicateBooking):
			writeJSON(w, 409, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, 400, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, 200, map[string]string{"status": "reserved"})
}

func handleLedgerReverse(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID      string
		Amount      int64
		ReferenceID string
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := store.ReverseForPayout(req.UserID, req.Amount, req.ReferenceID); err != nil {
		if errors.Is(err, errDuplicateBooking) {
			writeJSON(w, 409, map[string]string{"error": "already reversed"})
			return
		}
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "reversed"})
}
