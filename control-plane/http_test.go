package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCORSAllowsOnlyListedOrigins(t *testing.T) {
	h := withCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))

	req := httptest.NewRequest("OPTIONS", "/v1/enterprise", nil)
	req.Header.Set("Origin", "http://localhost:8090")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 204 || rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:8090" {
		t.Fatalf("allowed origin preflight: code=%d acao=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	req = httptest.NewRequest("OPTIONS", "/v1/enterprise", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("foreign origin preflight: code=%d acao=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	req = httptest.NewRequest("GET", "/healthz", nil) // server-to-server: no Origin
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("no-origin request: code=%d", rec.Code)
	}
}

func TestBodyLimit(t *testing.T) {
	var gotErr error
	h := withBodyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		gotErr = decodeJSON(r, &v)
	}))
	big := `{"a":"` + strings.Repeat("x", maxRequestBody) + `"}`
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(big)))
	if gotErr == nil || !strings.Contains(gotErr.Error(), "too large") {
		t.Fatalf("expected too-large error, got %v", gotErr)
	}
}

func TestRecoverReturns500(t *testing.T) {
	h := withRecover(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 {
		t.Fatalf("code=%d", rec.Code)
	}
}

func TestEnterpriseInputValidation(t *testing.T) {
	if err := validateEnterpriseInput("", "x"); err == nil {
		t.Error("empty name accepted")
	}
	if err := validateEnterpriseInput(strings.Repeat("a", maxCompanyNameLen+1), ""); err == nil {
		t.Error("over-long name accepted")
	}
	if err := validateEnterpriseInput("Acme", strings.Repeat("a", maxUseCaseLen+1)); err == nil {
		t.Error("over-long use case accepted")
	}
	if err := validateEnterpriseInput(`<img src=x onerror=alert(1)>`, "ok"); err != nil {
		t.Errorf("markup must be stored as text (escaping is the frontend's job), got %v", err)
	}
}
