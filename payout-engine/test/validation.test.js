'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { validatePayoutRequest } = require('../lib/validation');

const ok = { amount: 5000, rail: 'vtu', phone: '0803 000 0000', network: 'mtn' };
const KEY = 'abcdef12-key';

test('valid request is normalised', () => {
  const { value, error } = validatePayoutRequest(ok, KEY, ['vtu']);
  assert.strictEqual(error, undefined);
  assert.deepStrictEqual(value, { amount: 5000, rail: 'vtu', idempotencyKey: KEY, phone: '08030000000', network: 'MTN' });
});

test('rejects bad input before anything is reserved', () => {
  const bad = [
    [ok, undefined], [ok, 'short'],
    [{ ...ok, amount: '5000' }, KEY], [{ ...ok, amount: 50.5 }, KEY], [{ ...ok, amount: -1 }, KEY], [{ ...ok, amount: 10 ** 12 }, KEY],
    [{ ...ok, rail: 'crypto' }, KEY], [{ ...ok, rail: undefined }, KEY],
    [{ ...ok, phone: '12345' }, KEY], [{ ...ok, network: 'VODAFONE' }, KEY],
  ];
  for (const [body, key] of bad) {
    assert.ok(validatePayoutRequest(body, key, ['vtu']).error, `should reject ${JSON.stringify(body)} key=${key}`);
  }
});
