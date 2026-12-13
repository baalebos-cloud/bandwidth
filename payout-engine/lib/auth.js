'use strict';
const crypto = require('crypto');

function timingSafeEqualStr(a, b) {
  const bufA = Buffer.from(String(a));
  const bufB = Buffer.from(String(b));
  if (bufA.length !== bufB.length) return false;
  return crypto.timingSafeEqual(bufA, bufB);
}

const TOKEN_ISSUER = 'bandwidth-control-plane';
const TOKEN_AUDIENCE = 'bandwidth-user';

/**
 * Verifies the HS256 user tokens the control plane issues (via
 * /v1/auth/verify-otp), independently, using the shared AUTH_SECRET:
 * algorithm, signature, issuer, audience, required claims and expiry.
 * Returns the user id, or null for any invalid, tampered or expired token.
 * Revocation (logout) is NOT visible here; callers that move money also
 * ask the control plane via introspection.
 */
function verifyUserToken(token, secret) {
  const parts = (token || '').split('.');
  if (parts.length !== 3) return null;
  const [header, payload, sig] = parts;
  let hdr;
  try { hdr = JSON.parse(Buffer.from(header, 'base64url').toString('utf8')); }
  catch (e) { return null; }
  if (!hdr || hdr.alg !== 'HS256') return null;
  const expectedSigB64 = crypto.createHmac('sha256', secret).update(`${header}.${payload}`).digest('base64url');
  if (!timingSafeEqualStr(expectedSigB64, sig)) return null;
  let claims;
  try { claims = JSON.parse(Buffer.from(payload, 'base64url').toString('utf8')); }
  catch (e) { return null; }
  if (!claims || claims.iss !== TOKEN_ISSUER || claims.aud !== TOKEN_AUDIENCE) return null;
  if (!claims.sub || claims.user_id !== claims.sub || !claims.jti) return null;
  if (!claims.exp || Date.now() / 1000 > claims.exp) return null;
  return claims.sub;
}

function bearerToken(req) {
  const h = req.headers['authorization'] || '';
  return h.startsWith('Bearer ') ? h.slice(7) : '';
}

module.exports = { TOKEN_ISSUER, TOKEN_AUDIENCE, verifyUserToken, timingSafeEqualStr, bearerToken };
