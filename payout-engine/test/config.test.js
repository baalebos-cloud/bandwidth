'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { validateConfig } = require('../lib/config');

const good = 'a'.repeat(32);
test('dev mode allows unset secrets', () => {
  assert.deepStrictEqual(validateConfig({ APP_ENV: 'dev' }), []);
});
test('production (default) rejects unset, demo and short secrets', () => {
  assert.strictEqual(validateConfig({}).length, 2);
  assert.strictEqual(validateConfig({ AUTH_SECRET: 'DEMO-ONLY-INSECURE-SECRET-CHANGE-ME-XXXXXXXX', INTERNAL_SERVICE_KEY: good }).length, 1);
  assert.strictEqual(validateConfig({ AUTH_SECRET: 'short', INTERNAL_SERVICE_KEY: good }).length, 1);
});
test('admin key is optional but checked when set', () => {
  assert.deepStrictEqual(validateConfig({ AUTH_SECRET: good, INTERNAL_SERVICE_KEY: good }), []);
  assert.strictEqual(validateConfig({ AUTH_SECRET: good, INTERNAL_SERVICE_KEY: good, ADMIN_API_KEY: 'x' }).length, 1);
});
