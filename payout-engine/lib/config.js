'use strict';
/**
 * Startup configuration guard, mirroring control-plane/config.go.
 *
 * APP_ENV=dev keeps the hardcoded DEMO-ONLY-INSECURE fallbacks (with the
 * original loud warning). Any other value, including unset (default
 * "production"), refuses to start with a missing, demo or short secret.
 * ADMIN_API_KEY is optional: unset keeps the unfiltered payout list
 * unreachable rather than open, so it is only checked when set.
 */
const MIN_SECRET_LEN = 32;
const DEMO_PREFIX = 'DEMO-ONLY-INSECURE';

function secretProblem(value) {
  if (!value) return 'is not set';
  if (value.startsWith(DEMO_PREFIX)) return 'is still the hardcoded demo value';
  if (value.length < MIN_SECRET_LEN) return `is shorter than ${MIN_SECRET_LEN} characters`;
  return null;
}

function validateConfig(env) {
  const appEnv = env.APP_ENV || 'production';
  if (appEnv === 'dev') return [];
  const problems = [];
  for (const name of ['AUTH_SECRET', 'INTERNAL_SERVICE_KEY']) {
    const p = secretProblem(env[name]);
    if (p) problems.push(`${name} ${p}`);
  }
  if (env.ADMIN_API_KEY) {
    const p = secretProblem(env.ADMIN_API_KEY);
    if (p) problems.push(`ADMIN_API_KEY ${p}`);
  }
  return problems.sort();
}

module.exports = { validateConfig, secretProblem, MIN_SECRET_LEN };
