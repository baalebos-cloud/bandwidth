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

// Kobo to naira with thousands separators, in integer arithmetic.
function fmtGiB(bytes){ return ((Number(bytes) || 0) / 2**30).toFixed(2) + ' GiB'; }
function fmtMoney(minorUnits){
  const n = Number(minorUnits) || 0, abs = Math.abs(n);
  return (n < 0 ? '-' : '') + '₦' + Math.floor(abs/100).toLocaleString('en-US') + '.' + String(abs%100).padStart(2, '0');
}

const DEFAULTS = { cp: 'http://127.0.0.1:8080' };
const cfg = { cp: localStorage.getItem('ent_cp') || DEFAULTS.cp };
// The API key is a long-lived credential: keep it in sessionStorage
// (cleared when the tab closes), never localStorage.
let apiKey = sessionStorage.getItem('ent_api_key') || null;

async function fetchJSON(url, opts = {}){
  try {
    const headers = { ...(opts.headers || {}) };
    if (apiKey) headers['Authorization'] = `Bearer ${apiKey}`;
    const r = await fetch(url, { ...opts, headers });
    return { status: r.status, body: await r.json() };
  } catch(e){ return { status: 0, body: { error: e.message } }; }
}

function showSignup(){ document.getElementById('signup-view').style.display='block'; document.getElementById('console-view').style.display='none'; }
function showConsole(){ document.getElementById('signup-view').style.display='none'; document.getElementById('console-view').style.display='block'; }
function showConsoleLookup(){ document.getElementById('lookup-box').style.display='block'; }
function logout(){ apiKey = null; sessionStorage.removeItem('ent_api_key'); document.getElementById('header-switch').textContent=''; showSignup(); }

document.getElementById('su-submit').addEventListener('click', async () => {
  const name = document.getElementById('su-name').value.trim();
  const useCase = document.getElementById('su-usecase').value.trim();
  if (!name || !useCase) { alert('Company name and use case are required.'); return; }
  const { body } = await fetchJSON(cfg.cp + '/v1/enterprise/register', {
    method:'POST', headers:{'Content-Type':'application/json'},
    body: JSON.stringify({ CompanyName: name, UseCase: useCase })
  });
  if (body.APIKey){
    apiKey = body.APIKey;
    sessionStorage.setItem('ent_api_key', apiKey);
    alert('Save this API key somewhere safe — it is shown in full only this once: ' + apiKey);
    renderConsole();
  }
});

document.getElementById('lookup-submit').addEventListener('click', () => {
  const key = document.getElementById('lookup-key').value.trim();
  if (!key) return;
  apiKey = key;
  sessionStorage.setItem('ent_api_key', apiKey);
  renderConsole();
});

function copyKey(){
  const key = document.getElementById('c-apikey').textContent;
  navigator.clipboard.writeText(key).catch(()=>{});
}

async function renderConsole(){
  if (!apiKey){ showSignup(); return; }
  // whoami resolves the company from the API key itself — the key IS the
  // credential now, not a client ID typed in alongside it.
  const { status, body: c } = await fetchJSON(cfg.cp + '/v1/enterprise/whoami');
  if (status !== 200){ alert('API key not recognized.'); logout(); return; }

  showConsole();
  document.getElementById('header-switch').textContent = c.CompanyName;

  const banner = document.getElementById('kyb-banner');
  if (c.KYBStatus === 'pending'){
    banner.innerHTML = `<div class="banner pending"><span class="pill pending">Pending review</span> &nbsp;Your API key will activate once KYB review is complete. This usually reflects manual review in the ops queue.</div>`;
  } else if (c.KYBStatus === 'approved'){
    banner.innerHTML = `<div class="banner approved"><span class="pill approved">Approved</span> &nbsp;Your key is live — sessions will be issued for your requests.</div>`;
  } else {
    banner.innerHTML = `<div class="banner rejected"><span class="pill rejected">Rejected</span> &nbsp;${esc(c.RejectionReason || 'Contact support for details.')}</div>`;
  }

  document.getElementById('c-name').textContent = c.CompanyName;
  document.getElementById('c-tier').textContent = c.RateLimitGBDay + ' GiB/day';
  document.getElementById('c-used').textContent = fmtGiB(c.UsedTodayBytes);
  document.getElementById('c-credit').textContent = fmtMoney(c.CreditMinorUnits);
  document.getElementById('c-apikey').textContent = c.KYBStatus === 'approved' ? apiKey : 'sk_test_•••• (inactive until approved)';
  document.getElementById('c-curl').textContent =
`curl -x https://gateway.bandwidthplatform.example:8443 \\
  --proxy-user "${c.KYBStatus === 'approved' ? apiKey : 'sk_test_...'}:" \\
  https://example.com`;

  const { status: topupStatus, body: topups } = await fetchJSON(cfg.cp + '/v1/enterprise/topups');
  document.getElementById('topups-body').innerHTML = topupStatus !== 200
    ? '<tr><td colspan="3" class="empty">Could not load your top-ups.</td></tr>'
    : topups.map(t => `<tr><td>${esc(new Date(t.CreatedAt).toLocaleDateString())}</td><td>${esc(fmtMoney(t.AmountMinorUnits))}</td><td>${esc(t.BankReference)}</td></tr>`).join('')
      || '<tr><td colspan="3" class="empty">No top-ups yet.</td></tr>';

  // Scoped to this enterprise only — the portal never had, and should
  // never gain, visibility into other enterprises' traffic.
  const { body: sessions } = await fetchJSON(cfg.cp + '/v1/sessions/mine');
  const mine = Array.isArray(sessions) ? sessions : [];
  const tbody = document.getElementById('sessions-body');
  tbody.innerHTML = mine.length ? mine.map(s => `<tr><td>${esc(String(s.SessionID).slice(0,18))}…</td><td>${esc(s.Status)}</td><td>${esc(s.GatewayConfirmedBytes ?? 0)}</td></tr>`).join('')
    : '<tr><td colspan="3" class="empty">No sessions yet.</td></tr>';
}

bindActions({ showConsoleLookup, copyKey, logout });

if (apiKey) renderConsole(); else showSignup();
setInterval(() => { if (apiKey) renderConsole(); }, 8000);
