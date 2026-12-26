'use strict';
// Every value that came from an API is untrusted: escape it before it
// goes anywhere near innerHTML.
function esc(v){
  return String(v ?? '').replace(/[&<>"'`]/g, ch => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;','`':'&#96;'}[ch]));
}

// Inline onclick handlers are not allowed under the page's CSP
// (script-src 'self'), so buttons declare data-action and one delegated
// listener dispatches them.
function bindActions(actions){
  document.addEventListener('click', (ev) => {
    const el = ev.target.closest('[data-action]');
    if (!el || !actions[el.dataset.action]) return;
    ev.preventDefault();
    actions[el.dataset.action](el.dataset.arg);
  });
}

const DEFAULTS = { cp: 'http://127.0.0.1:8080', pe: 'http://127.0.0.1:8081' };
const cfg = {
  cp: localStorage.getItem('wallet_cp') || DEFAULTS.cp,
  pe: localStorage.getItem('wallet_pe') || DEFAULTS.pe,
  token: localStorage.getItem('wallet_token') || '',
  userId: localStorage.getItem('wallet_user_id') || '',
};

// --- Login flow: real OTP request/verify against the control plane ---
let pendingPhone = '';

document.getElementById('login-send-otp').addEventListener('click', async () => {
  const phone = document.getElementById('login-phone').value.trim();
  const statusEl = document.getElementById('login-status');
  if (!phone) { statusEl.textContent = 'Enter a phone number.'; statusEl.className = 'status err'; return; }
  statusEl.textContent = 'Sending…'; statusEl.className = 'status';
  const result = await fetchJSON(cfg.cp + '/v1/auth/request-otp', {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ PhoneNumber: phone })
  });
  if (result.__error || result.error) { statusEl.textContent = result.error || 'Could not send code.'; statusEl.className = 'status err'; return; }
  pendingPhone = phone;
  document.getElementById('login-step-phone').style.display = 'none';
  document.getElementById('login-step-otp').style.display = 'block';
  statusEl.textContent = 'Code sent.'; statusEl.className = 'status ok';
  // Reference-build-only: no real SMS provider is wired up, so the demo
  // shows the code directly instead of it arriving by text. A production
  // build removes this entirely — see control-plane's own comment on
  // handleRequestOTP for the same honest caveat.
  if (result.code_for_demo_only) {
    const note = document.getElementById('demo-note');
    note.style.display = 'block';
    note.textContent = `Reference build (no SMS configured) — your code is ${result.code_for_demo_only}`;
  }
});

document.getElementById('login-verify-otp').addEventListener('click', async () => {
  const code = document.getElementById('login-otp').value.trim();
  const statusEl = document.getElementById('login-status');
  const result = await fetchJSON(cfg.cp + '/v1/auth/verify-otp', {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ PhoneNumber: pendingPhone, Code: code })
  });
  if (result.__error || result.error) { statusEl.textContent = result.error || 'Incorrect code.'; statusEl.className = 'status err'; return; }
  cfg.token = result.token;
  cfg.userId = result.user_id;
  localStorage.setItem('wallet_token', cfg.token);
  localStorage.setItem('wallet_user_id', cfg.userId);
  document.getElementById('login-screen').style.display = 'none';
  document.getElementById('app-main').style.display = 'block';
  loadAll();
});

function logout(){
  cfg.token = ''; cfg.userId = '';
  localStorage.removeItem('wallet_token'); localStorage.removeItem('wallet_user_id');
  document.getElementById('app-main').style.display = 'none';
  document.getElementById('login-screen').style.display = 'block';
  document.getElementById('login-step-phone').style.display = 'block';
  document.getElementById('login-step-otp').style.display = 'none';
}

// User-initiated sign out also revokes the token server-side, so a copy
// of it (e.g. left in another tab or stolen) stops working too.
async function signOut(){
  if (cfg.token) {
    try {
      await fetch(cfg.cp + '/v1/auth/logout', { method: 'POST', headers: { Authorization: `Bearer ${cfg.token}` } });
    } catch (e) { /* best effort: the local session is cleared regardless */ }
  }
  logout();
}

if (cfg.token && cfg.userId) {
  document.getElementById('login-screen').style.display = 'none';
  document.getElementById('app-main').style.display = 'block';
}

function naira(minor){ return '₦' + (minor/100).toLocaleString('en-NG', {minimumFractionDigits:2, maximumFractionDigits:2}); }
async function fetchJSON(url, opts = {}){
  try {
    const headers = { ...(opts.headers || {}) };
    if (cfg.token) headers['Authorization'] = `Bearer ${cfg.token}`;
    const r = await fetch(url, { ...opts, headers });
    if (r.status === 401 && cfg.token) { logout(); return { __error: 'session expired' }; }
    return await r.json();
  } catch(e){ return { __error: e.message }; }
}

async function loadWallet(){
  const w = await fetchJSON(cfg.cp + '/v1/wallet/' + cfg.userId);
  // On an error keep the last balance on screen: 0 would look like lost money.
  if (!Number.isInteger(w.balance_minor_units)) return;
  const [whole, cents] = naira(w.balance_minor_units).replace('₦','').split('.');
  document.getElementById('balance').innerHTML = '₦' + esc(whole) + '<small>.' + esc(cents||'00') + '</small>';
  document.getElementById('pending').textContent = naira(w.pending_minor_units || 0);
}

async function loadActivity(){
  const history = await fetchJSON(cfg.cp + '/v1/ledger/history/' + cfg.userId);
  const list = document.getElementById('activity-list');
  if (!Array.isArray(history) || history.length === 0){ list.innerHTML = '<div class="empty">No activity yet. Share some bandwidth to start earning.</div>'; return; }

  // 'usage' is one hour's traffic for one customer; 'bandwidth_earning' is
  // how single sessions were paid before that.
  const isEarning = e => e.ReferenceType === 'usage' || e.ReferenceType === 'bandwidth_earning';
  let totalEarned = 0;
  history.forEach(e => { if (isEarning(e) && e.Direction === 'credit') totalEarned += e.AmountMinorUnits; });
  document.getElementById('total-earned').textContent = naira(totalEarned);

  list.innerHTML = history.slice(0, 25).map(e => {
    const isCredit = e.Direction === 'credit';
    const label = isEarning(e) ? 'Bandwidth shared'
                : e.ReferenceType === 'payout' ? 'Redeemed'
                : e.ReferenceType === 'payout_reversal' ? 'Redemption refunded'
                : e.ReferenceType;
    const when = new Date(e.CreatedAt).toLocaleString('en-NG', { day:'numeric', month:'short', hour:'2-digit', minute:'2-digit' });
    return `<div class="tx">
      <div><div class="desc">${esc(label)}</div><div class="when">${esc(when)}</div></div>
      <div class="amt ${isCredit ? 'pos':'neg'}">${isCredit?'+':'−'}${esc(naira(e.AmountMinorUnits))}</div>
    </div>`;
  }).join('');
}

function loadAll(){ loadWallet(); loadActivity(); }

let redeemType = 'airtime';
// One idempotency key per redemption attempt: a double click or a retry
// after a network error replays the same request instead of paying twice.
let redeemKey = null;
function newRedeemKey(){ return (crypto.randomUUID ? crypto.randomUUID() : String(Date.now()) + Math.random().toString(36).slice(2)); }
function openRedeem(type){
  redeemType = type;
  redeemKey = newRedeemKey();
  document.getElementById('modal-title').textContent = type === 'airtime' ? 'Redeem as airtime' : 'Redeem as data bundle';
  document.getElementById('modal-status').innerHTML = '';
  document.getElementById('modal').classList.add('open');
}
function closeModal(){ document.getElementById('modal').classList.remove('open'); }

async function submitRedeem(){
  const nairaAmount = parseFloat(document.getElementById('redeem-amount').value);
  const network = document.getElementById('redeem-network').value;
  const phone = document.getElementById('redeem-phone').value.trim();
  const statusEl = document.getElementById('modal-status');
  const btn = document.getElementById('confirm-btn');

  if (!nairaAmount || nairaAmount <= 0 || !phone){
    statusEl.innerHTML = '<div class="status-note bad">Enter an amount and phone number.</div>';
    return;
  }
  btn.disabled = true; btn.textContent = 'Processing…';
  const result = await fetchJSON(cfg.pe + '/v1/payouts', {
    method: 'POST', headers: {'Content-Type':'application/json', 'Idempotency-Key': redeemKey},
    body: JSON.stringify({ amount: Math.round(nairaAmount*100), rail: 'vtu', phone, network }) // userId comes from the Bearer token server-side now
  });
  btn.disabled = false; btn.textContent = 'Redeem';

  if (result.__error || (result.error)) {
    statusEl.innerHTML = `<div class="status-note bad">${esc(result.error || 'Could not reach the payout service.')}</div>`;
    return;
  }
  if (result.status === 'success' || result.status === 'failed') redeemKey = newRedeemKey(); // attempt finished
  if (result.status === 'success'){
    statusEl.innerHTML = `<div class="status-note ok">Sent! ₦${esc(nairaAmount)} ${esc(redeemType)} is on its way to ${esc(phone)}.</div>`;
    loadAll();
    setTimeout(closeModal, 1600);
  } else if (result.status === 'failed'){
    statusEl.innerHTML = `<div class="status-note bad">Couldn't complete this redemption — your balance has been restored. (${esc(result.failureReason || '')})</div>`;
    loadAll();
  } else if (result.status === 'needs_review'){
    statusEl.innerHTML = `<div class="status-note ok">Your redemption is being confirmed with the provider. The amount is held until it completes or is refunded.</div>`;
    loadAll();
  } else {
    statusEl.innerHTML = `<div class="status-note ok">Request received — processing.</div>`;
    loadAll();
  }
}

bindActions({ openRedeem, loadAll, logout: signOut, closeModal, submitRedeem });

if (cfg.token && cfg.userId) loadAll(); // otherwise the login screen is shown instead — see above
setInterval(() => { if (cfg.token && cfg.userId) loadAll(); }, 10000);
