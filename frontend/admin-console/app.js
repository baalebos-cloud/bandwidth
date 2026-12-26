'use strict';
// The admin key is kept in sessionStorage (cleared when the tab closes),
// never localStorage.
// Every value that came from an API is untrusted (company names, use
// cases and rejection reasons are typed by anonymous signups): escape it
// before it goes anywhere near innerHTML.
function esc(v){
  return String(v ?? '').replace(/[&<>"'`]/g, ch => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;','`':'&#96;'}[ch]));
}

const DEFAULTS = { cp: 'http://127.0.0.1:8080', pe: 'http://127.0.0.1:8081' };
const cfg = {
  cp: localStorage.getItem('ops_cp') || DEFAULTS.cp,
  pe: localStorage.getItem('ops_pe') || DEFAULTS.pe,
  adminKey: sessionStorage.getItem('ops_admin_key') || '',
};

function fmtNaira(minorUnits){ return '₦' + (minorUnits/100).toFixed(2); }
// Kobo to naira with thousands separators, in integer arithmetic.
function fmtMoney(minorUnits){
  const n = Number(minorUnits) || 0, abs = Math.abs(n);
  return (n < 0 ? '-' : '') + '₦' + Math.floor(abs/100).toLocaleString('en-US') + '.' + String(abs%100).padStart(2, '0');
}
function fmtGiB(bytes){ return ((Number(bytes) || 0) / 2**30).toFixed(2) + ' GiB'; }
function truncate(s, n=18){ s = String(s ?? ''); return esc(s.length > n ? s.slice(0, n) + '…' : s); }
function pill(status){ return `<span class="pill ${esc(status)}">${esc(status)}</span>`; }

async function fetchJSON(url, opts = {}){
  try {
    const headers = { ...(opts.headers || {}), 'Authorization': `Bearer ${cfg.adminKey}` };
    const res = await fetch(url, { ...opts, headers });
    if (res.status === 401) { doLogout('Session expired or key rejected — sign in again.'); return { __error: 'unauthorized' }; }
    return await res.json();
  } catch(e) {
    return { __error: e.message };
  }
}

function doLogout(message){
  cfg.adminKey = '';
  sessionStorage.removeItem('ops_admin_key');
  document.getElementById('app-shell').style.display = 'none';
  document.getElementById('login-gate').style.display = 'block';
  if (message) document.getElementById('login-error').textContent = message;
}

document.getElementById('login-submit').addEventListener('click', async () => {
  const key = document.getElementById('login-key').value.trim();
  const errEl = document.getElementById('login-error');
  errEl.textContent = '';
  if (!key) { errEl.textContent = 'Enter a key.'; return; }
  // Verify by calling a real admin-protected endpoint rather than just
  // trusting whatever was typed.
  const res = await fetch(cfg.cp + '/v1/enterprise', { headers: { 'Authorization': `Bearer ${key}` } });
  if (res.status !== 200) { errEl.textContent = 'Key rejected by the control plane.'; return; }
  cfg.adminKey = key;
  sessionStorage.setItem('ops_admin_key', key);
  document.getElementById('login-gate').style.display = 'none';
  document.getElementById('app-shell').style.display = 'grid';
  loadAll();
});

if (cfg.adminKey) {
  document.getElementById('login-gate').style.display = 'none';
  document.getElementById('app-shell').style.display = 'grid';
}

async function loadQueue(){
  const clients = await fetchJSON(cfg.cp + '/v1/enterprise');
  const body = document.getElementById('queue-body');
  if (!Array.isArray(clients) || clients.length === 0){ body.innerHTML = '<tr><td colspan="5" class="empty">No enterprise clients registered yet.</td></tr>'; return; }
  body.innerHTML = clients.map(c => `
    <tr>
      <td>${esc(c.CompanyName)}</td>
      <td>${esc(c.DeclaredUseCase || '—')}</td>
      <td class="mono">${truncate(c.ID)}</td>
      <td>${pill(c.KYBStatus)}</td>
      <td>${c.KYBStatus === 'pending' ? `
        <button class="btn primary" data-action="approve" data-id="${esc(c.ID)}">Approve</button>
        <button class="btn danger" data-action="reject" data-id="${esc(c.ID)}">Reject</button>` : ''}
      </td>
    </tr>`).join('');
}

document.getElementById('queue-body').addEventListener('click', (ev) => {
  const btn = ev.target.closest('button[data-action]');
  if (!btn) return;
  if (btn.dataset.action === 'approve') approve(btn.dataset.id);
  if (btn.dataset.action === 'reject') reject(btn.dataset.id);
});

async function approve(id){
  await fetchJSON(cfg.cp + '/v1/enterprise/approve', { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ ID: id }) });
  loadQueue();
}
async function reject(id){
  const reason = prompt('Rejection reason (shown only internally):', 'Declared use case not eligible for pilot');
  if (reason === null) return;
  await fetchJSON(cfg.cp + '/v1/enterprise/reject', { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ ID: id, Reason: reason }) });
  loadQueue();
}

// "50,000.50" -> 5000050. Returns null for anything that is not plainly an
// amount, so a typo is never rounded or guessed into money.
function parseNaira(text){
  const m = /^(\d{1,3}(?:,\d{3})+|\d+)(?:\.(\d{1,2}))?$/.exec(text.trim());
  if (!m) return null;
  const minor = Number(m[1].replace(/,/g, '')) * 100 + Number((m[2] || '').padEnd(2, '0'));
  return Number.isSafeInteger(minor) && minor > 0 ? minor : null;
}

async function loadCredit(){
  const [clients, topups] = await Promise.all([
    fetchJSON(cfg.cp + '/v1/enterprise'), fetchJSON(cfg.cp + '/v1/admin/topups')]);

  if (Array.isArray(clients)){
    // Rebuilt on every refresh: keep whatever the admin had selected.
    const select = document.getElementById('tu-customer');
    const chosen = select.value;
    select.innerHTML = '<option value="">Choose a customer</option>' + clients.filter(c => c.KYBStatus === 'approved')
      .map(c => `<option value="${esc(c.ID)}">${esc(c.CompanyName)} (${esc(String(c.ID).slice(0, 8))})</option>`).join('');
    select.value = chosen;
    if (select.selectedIndex < 0) select.value = '';
  }
  document.getElementById('credit-body').innerHTML = !Array.isArray(clients)
    ? '<tr><td colspan="5" class="empty">Could not load balances.</td></tr>'
    : clients.map(c => `
    <tr>
      <td>${esc(c.CompanyName)}</td>
      <td class="mono">${truncate(c.ID)}</td>
      <td>${pill(c.KYBStatus)}</td>
      <td class="mono">${esc(fmtMoney(c.CreditMinorUnits))}</td>
      <td class="mono">${esc(fmtGiB(c.UsedTodayBytes))} of ${esc(c.RateLimitGBDay)}</td>
    </tr>`).join('') || '<tr><td colspan="5" class="empty">No enterprise clients registered yet.</td></tr>';
  document.getElementById('topups-body').innerHTML = !Array.isArray(topups)
    ? '<tr><td colspan="5" class="empty">Could not load top-ups.</td></tr>'
    : topups.map(t => `
    <tr>
      <td>${esc(new Date(t.CreatedAt).toLocaleString())}</td>
      <td>${esc(t.CompanyName)}</td>
      <td class="mono">${esc(fmtMoney(t.AmountMinorUnits))}</td>
      <td class="mono">${esc(t.BankReference)}</td>
      <td>${esc(t.Note || '—')}</td>
    </tr>`).join('') || '<tr><td colspan="5" class="empty">No top-ups yet.</td></tr>';
}

async function submitTopUp(){
  const el = id => document.getElementById(id);
  const message = (text, ok) => { el('tu-message').textContent = text; el('tu-message').className = 'form-msg ' + (ok ? 'ok' : 'bad'); };
  const id = el('tu-customer').value;
  const amount = parseNaira(el('tu-amount').value);
  const reference = el('tu-reference').value.trim();
  if (!id) return message('Choose a customer.');
  if (amount === null) return message('Enter the amount in naira, for example 50,000.00.');
  if (!reference) return message('Enter the bank reference.');
  const customer = el('tu-customer').selectedOptions[0].textContent;
  if (!confirm(`Credit ${fmtMoney(amount)} to ${customer}?\nBank reference: ${reference}\nThis can't be edited or deleted afterwards.`)) return;

  el('tu-submit').disabled = true;
  message('');
  const res = await fetchJSON(cfg.cp + '/v1/admin/enterprise/' + encodeURIComponent(id) + '/topup', {
    method:'POST', headers:{'Content-Type':'application/json'},
    body: JSON.stringify({ AmountMinorUnits: amount, BankReference: reference, Note: el('tu-note').value })
  });
  el('tu-submit').disabled = false;
  if (res.ID){
    message(`Credited ${fmtMoney(res.AmountMinorUnits)} to ${res.CompanyName}.`, true);
    ['tu-amount', 'tu-reference', 'tu-note'].forEach(f => { el(f).value = ''; });
  } else if (res.existing){
    message(`Not credited: this reference was already used for ${fmtMoney(res.existing.AmountMinorUnits)} to ${res.existing.CompanyName}.`);
  } else if (res.__error){
    message('No answer from the control plane. Check the list below before trying again.');
  } else {
    message(res.error || 'Top-up failed.');
  }
  loadCredit();
}
document.getElementById('tu-submit').addEventListener('click', submitTopUp);

async function loadNodes(){
  const nodes = await fetchJSON(cfg.cp + '/v1/nodes');
  const body = document.getElementById('nodes-body');
  if (!Array.isArray(nodes) || nodes.length === 0){ body.innerHTML = '<tr><td colspan="5" class="empty">No nodes registered yet.</td></tr>'; return; }
  body.innerHTML = nodes.map(n => {
    const trustClass = n.TrustScore >= 60 ? '' : n.TrustScore >= 40 ? 'mid' : 'low';
    return `<tr>
      <td class="mono">${truncate(n.ID)}</td>
      <td class="mono">${truncate(n.UserID)}</td>
      <td>${pill(n.Status)}</td>
      <td><span class="trust-bar ${trustClass}"><i style="width:${Math.max(0,Math.min(100,Number(n.TrustScore)||0))}%"></i></span>${esc(Number(n.TrustScore).toFixed(1))}</td>
      <td>${n.IsDatacenterASN ? pill('rejected').replace('rejected','flagged') : '—'}</td>
    </tr>`;
  }).join('');
}

async function loadSessions(){
  const sessions = await fetchJSON(cfg.cp + '/v1/sessions/list');
  const body = document.getElementById('sessions-body');
  if (!Array.isArray(sessions) || sessions.length === 0){ body.innerHTML = '<tr><td colspan="7" class="empty">No sessions yet.</td></tr>'; return; }
  body.innerHTML = sessions.map(s => {
    const scoreLabel = (s.MLFraudScore === null || s.MLFraudScore === undefined) ? '<span style="color:var(--muted)">unscored</span>'
      : `<span class="pill ${s.MLFraudFlag ? 'rejected' : 'approved'}">${esc((Number(s.MLFraudScore)*100).toFixed(1))}%</span>`;
    return `<tr>
      <td class="mono">${truncate(s.SessionID)}</td>
      <td class="mono">${truncate(s.NodeID)}</td>
      <td class="mono">${truncate(s.EnterpriseClientID)}</td>
      <td>${pill(s.Status)}</td>
      <td class="mono">${esc(s.GatewayConfirmedBytes ?? 0)}</td>
      <td class="mono">${esc(s.ClientReportedBytes ?? 0)}</td>
      <td>${scoreLabel}</td>
    </tr>`;
  }).join('');
}

async function loadPayouts(){
  const payouts = await fetchJSON(cfg.pe + '/v1/payouts');
  const body = document.getElementById('payouts-body');
  if (!Array.isArray(payouts) || payouts.length === 0){ body.innerHTML = '<tr><td colspan="6" class="empty">No payouts yet, or the payout-engine is not reachable at ' + esc(cfg.pe) + '.</td></tr>'; return; }
  body.innerHTML = payouts.map(p => `
    <tr>
      <td class="mono">${truncate(p.id)}</td>
      <td class="mono">${truncate(p.userId)}</td>
      <td>${esc(fmtNaira(p.amount))}</td>
      <td>${esc(p.rail)}</td>
      <td>${esc(p.provider || '—')}</td>
      <td>${pill(p.status)}</td>
    </tr>`).join('');
}

function loadAll(){ loadQueue(); loadCredit(); loadNodes(); loadSessions(); loadPayouts(); }

document.querySelectorAll('nav button[data-view]').forEach(btn => {
  btn.addEventListener('click', () => {
    document.querySelectorAll('nav button[data-view]').forEach(b => b.classList.remove('active'));
    btn.classList.add('active');
    ['queue','credit','nodes','sessions','payouts','settings'].forEach(v => {
      document.getElementById('view-' + v).style.display = (v === btn.dataset.view) ? 'block' : 'none';
    });
  });
});

document.getElementById('refresh-btn').addEventListener('click', loadAll);
document.getElementById('cfg-cp').value = cfg.cp;
document.getElementById('cfg-pe').value = cfg.pe;
document.getElementById('cfg-save').addEventListener('click', () => {
  cfg.cp = document.getElementById('cfg-cp').value.trim() || DEFAULTS.cp;
  cfg.pe = document.getElementById('cfg-pe').value.trim() || DEFAULTS.pe;
  localStorage.setItem('ops_cp', cfg.cp);
  localStorage.setItem('ops_pe', cfg.pe);
  loadAll();
});
document.getElementById('cfg-logout')?.addEventListener('click', () => doLogout());

if (cfg.adminKey) loadAll(); // otherwise the login gate is shown instead — see above
setInterval(() => { if (cfg.adminKey) loadAll(); }, 8000);
