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

test('accepts a valid token', () => {
  assert.strictEqual(verifyUserToken(sign({ user_id: 'u1', exp: future() }), SECRET), 'u1');
});
test('rejects a token signed with another secret', () => {
  assert.strictEqual(verifyUserToken(sign({ user_id: 'u1', exp: future() }, 'y'.repeat(40)), SECRET), null);
});
test('rejects an expired token', () => {
  assert.strictEqual(verifyUserToken(sign({ user_id: 'u1', exp: 1 }), SECRET), null);
});
test('rejects malformed tokens', () => {
  for (const t of ['', 'a.b', 'a.b.c.d', undefined]) assert.strictEqual(verifyUserToken(t, SECRET), null);
});
