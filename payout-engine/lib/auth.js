'use strict';
const crypto = require('crypto');

function timingSafeEqualStr(a, b) {
  const bufA = Buffer.from(String(a));
  const bufB = Buffer.from(String(b));
  if (bufA.length !== bufB.length) return false;
  return crypto.timingSafeEqual(bufA, bufB);
}

/**
 * Verifies the HS256 user tokens the control plane issues (via
 * /v1/auth/verify-otp), independently, using the shared AUTH_SECRET.
 * Returns the user id, or null for any invalid, tampered or expired token.
 */
function verifyUserToken(token, secret) {
  const parts = (token || '').split('.');
  if (parts.length !== 3) return null;
  const [header, payload, sig] = parts;
  const expectedSigB64 = crypto.createHmac('sha256', secret).update(`${header}.${payload}`).digest('base64url');
  if (!timingSafeEqualStr(expectedSigB64, sig)) return null;
  let claims;
  try { claims = JSON.parse(Buffer.from(payload, 'base64url').toString('utf8')); }
  catch (e) { return null; }
  if (!claims.exp || Date.now() / 1000 > claims.exp) return null;
  return claims.user_id || null;
}

function bearerToken(req) {
  const h = req.headers['authorization'] || '';
  return h.startsWith('Bearer ') ? h.slice(7) : '';
}

module.exports = { verifyUserToken, timingSafeEqualStr, bearerToken };
