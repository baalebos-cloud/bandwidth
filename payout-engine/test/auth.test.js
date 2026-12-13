'use strict';
const test = require('node:test');
const assert = require('node:assert');
const crypto = require('crypto');
const { verifyUserToken } = require('../lib/auth');

const SECRET = 'x'.repeat(40);
function sign(claims, secret = SECRET) {
  const h = Buffer.from('{"alg":"HS256","typ":"JWT"}').toString('base64url');
  const p = Buffer.from(JSON.stringify(claims)).toString('base64url');
  const s = crypto.createHmac('sha256', secret).update(`${h}.${p}`).digest('base64url');
  return `${h}.${p}.${s}`;
}
const future = () => Math.floor(Date.now() / 1000) + 3600;
const claims = (over = {}) => ({
  iss: 'bandwidth-control-plane', aud: 'bandwidth-user', sub: 'u1', user_id: 'u1',
  iat: 1, exp: future(), jti: 'abc', orig_iat: 1, ...over,
});

test('accepts a valid token', () => {
  assert.strictEqual(verifyUserToken(sign(claims()), SECRET), 'u1');
});
test('rejects a token signed with another secret', () => {
  assert.strictEqual(verifyUserToken(sign(claims(), 'y'.repeat(40)), SECRET), null);
});
test('rejects an expired token', () => {
  assert.strictEqual(verifyUserToken(sign(claims({ exp: 1 })), SECRET), null);
});
test('rejects malformed tokens', () => {
  for (const t of ['', 'a.b', 'a.b.c.d', undefined]) assert.strictEqual(verifyUserToken(t, SECRET), null);
});
test('rejects a token for another issuer or audience', () => {
  assert.strictEqual(verifyUserToken(sign(claims({ aud: 'other' })), SECRET), null);
  assert.strictEqual(verifyUserToken(sign(claims({ iss: 'other' })), SECRET), null);
});
test('rejects tokens with missing or inconsistent subject claims', () => {
  assert.strictEqual(verifyUserToken(sign(claims({ user_id: 'u2' })), SECRET), null);
  assert.strictEqual(verifyUserToken(sign(claims({ jti: '' })), SECRET), null);
});
test('rejects alg=none', () => {
  const h = Buffer.from('{"alg":"none"}').toString('base64url');
  const p = Buffer.from(JSON.stringify(claims())).toString('base64url');
  assert.strictEqual(verifyUserToken(`${h}.${p}.`, SECRET), null);
});
