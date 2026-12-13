package main

import (
	"strings"
	"testing"
)

func withAppEnv(t *testing.T, env string) {
	t.Helper()
	old := appEnv
	appEnv = env
	t.Cleanup(func() { appEnv = old })
}

func TestValidateConfigDevAllowsDemoSecrets(t *testing.T) {
	withAppEnv(t, "dev")
	if p := validateConfig(map[string]string{"AUTH_SECRET": ""}, nil); len(p) != 0 {
		t.Fatalf("dev mode should accept unset secrets, got %v", p)
	}
}

func TestValidateConfigProductionRejectsBadSecrets(t *testing.T) {
	withAppEnv(t, "production")
	good := strings.Repeat("a", minSecretLen)
	cases := map[string]string{
		"unset": "",
		"demo":  "DEMO-ONLY-INSECURE-SECRET-CHANGE-ME-PADDING-PADDING",
		"short": "tooshort",
	}
	for name, v := range cases {
		if p := validateConfig(map[string]string{"AUTH_SECRET": v}, nil); len(p) != 1 {
			t.Errorf("%s: expected 1 problem, got %v", name, p)
		}
	}
	if p := validateConfig(map[string]string{"AUTH_SECRET": good}, nil); len(p) != 0 {
		t.Errorf("good secret rejected: %v", p)
	}
}

func TestValidateConfigOptionalSecretOnlyCheckedWhenSet(t *testing.T) {
	withAppEnv(t, "production")
	if p := validateConfig(nil, map[string]string{"ADMIN_API_KEY": ""}); len(p) != 0 {
		t.Errorf("unset optional secret should be allowed (keeps admin routes unreachable), got %v", p)
	}
	if p := validateConfig(nil, map[string]string{"ADMIN_API_KEY": "short"}); len(p) != 1 {
		t.Errorf("weak optional secret should be rejected, got %v", p)
	}
}
