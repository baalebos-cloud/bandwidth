package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// appEnv selects how strictly configuration is checked at startup.
//
//   - "dev": the hardcoded DEMO-ONLY-INSECURE fallbacks are allowed, with a
//     loud warning, exactly as before. Use this for local work and the test
//     suites only.
//   - anything else (default "production"): the service refuses to start
//     if a required secret is unset, still set to a demo value, or too
//     short to be a real random secret.
//
// Defaulting to "production" means a forgotten APP_ENV fails closed rather
// than silently running with publicly known secrets.
var appEnv = envOr("APP_ENV", "production")

func isDevEnv() bool { return appEnv == "dev" }

const minSecretLen = 32

// demoSecretPrefix marks every hardcoded fallback in this repository.
const demoSecretPrefix = "DEMO-ONLY-INSECURE"

// secretProblem returns a human-readable reason why value is not an
// acceptable production secret, or "" if it is fine.
func secretProblem(value string) string {
	switch {
	case value == "":
		return "is not set"
	case strings.HasPrefix(value, demoSecretPrefix):
		return "is still the hardcoded demo value"
	case len(value) < minSecretLen:
		return fmt.Sprintf("is shorter than %d characters", minSecretLen)
	}
	return ""
}

// validateConfig checks the secrets this service depends on. required
// secrets must be valid; optional ones (ADMIN_API_KEY, whose absence keeps
// the admin routes unreachable rather than open) are only checked if set.
// It returns every problem found, so an operator can fix them in one pass.
func validateConfig(required, optional map[string]string) []string {
	if isDevEnv() {
		return nil
	}
	var problems []string
	for name, v := range required {
		if p := secretProblem(v); p != "" {
			problems = append(problems, name+" "+p)
		}
	}
	for name, v := range optional {
		if v == "" {
			continue
		}
		if p := secretProblem(v); p != "" {
			problems = append(problems, name+" "+p)
		}
	}
	sort.Strings(problems)
	return problems
}

func mustValidateConfig() {
	problems := validateConfig(
		map[string]string{
			"AUTH_SECRET":          os.Getenv("AUTH_SECRET"),
			"INTERNAL_SERVICE_KEY": os.Getenv("INTERNAL_SERVICE_KEY"),
		},
		map[string]string{
			"ADMIN_API_KEY": os.Getenv("ADMIN_API_KEY"),
		},
	)
	if len(problems) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "FATAL: refusing to start with APP_ENV=%q:\n", appEnv)
	for _, p := range problems {
		fmt.Fprintf(os.Stderr, "  - %s\n", p)
	}
	fmt.Fprintln(os.Stderr, "Set real random values (e.g. `openssl rand -hex 32`), or set APP_ENV=dev for local demo use only.")
	os.Exit(1)
}
