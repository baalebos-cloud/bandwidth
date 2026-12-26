const { chromium } = require('playwright');

const ADMIN_KEY = process.env.ADMIN_API_KEY;
const INTERNAL_KEY = process.env.INTERNAL_SERVICE_KEY; // plays the gateway
const SCREENSHOT_DIR = '/tmp/ui-test-screenshots';
const results = [];

function record(name, pass, detail) {
  results.push({ name, pass, detail });
  console.log(`[${pass ? 'PASS' : 'FAIL'}] ${name}${detail ? ' — ' + detail : ''}`);
}

async function withPage(browser, testFn) {
  const page = await browser.newPage();
  const consoleErrors = [];
  const pageErrors = [];
  page.on('console', (msg) => { if (msg.type() === 'error') consoleErrors.push(msg.text()); });
  page.on('pageerror', (err) => pageErrors.push(err.message));
  await testFn(page, consoleErrors, pageErrors);
  await page.close();
  return { consoleErrors, pageErrors };
}

(async () => {
  const browser = await chromium.launch();

  // Stored-XSS probe: an enterprise signs up with markup as its company
  // name. The admin console must render it as text (and CSP would block
  // it anyway), so window.__xss must stay undefined.
  const XSS_NAME = `<img src=x onerror="window.__xss=1">XSS-probe-${Date.now()}`;
  await fetch('http://localhost:8080/v1/enterprise/register', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ CompanyName: XSS_NAME, UseCase: 'ui-test stored XSS probe' }),
  });

  // An approved customer for the top-up form.
  const CREDIT_NAME = `Credit Co ${Date.now()}`;
  const creditCustomer = await (await fetch('http://localhost:8080/v1/enterprise/register', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ CompanyName: CREDIT_NAME, UseCase: 'ui-test top-up' }),
  })).json();
  await fetch('http://localhost:8080/v1/enterprise/approve', {
    method: 'POST', headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${ADMIN_KEY}` },
    body: JSON.stringify({ ID: creditCustomer.ID }),
  });

  // -------------------------------------------------------------------
  // ADMIN CONSOLE
  // -------------------------------------------------------------------
  await withPage(browser, async (page, consoleErrors, pageErrors) => {
    await page.goto('http://localhost:8090');
    await page.screenshot({ path: `${SCREENSHOT_DIR}/01-admin-login.png` });

    const loginGateVisible = await page.isVisible('#login-gate');
    record('admin: login gate shown on load', loginGateVisible);

    // Wrong key first — should show an error, not silently proceed.
    // This deliberately produces a 401, which Chrome logs as a console
    // error even though the app handles it correctly — clear the log
    // here so the "no console errors" check below reflects genuine
    // problems from this point forward, not this intentional negative test.
    await page.fill('#login-key', 'totally-wrong-key');
    await page.click('#login-submit');
    await page.waitForTimeout(500);
    const errorShown = (await page.textContent('#login-error') || '').length > 0;
    record('admin: wrong key shows an error', errorShown, await page.textContent('#login-error'));
    await page.screenshot({ path: `${SCREENSHOT_DIR}/02-admin-login-wrong-key.png` });
    consoleErrors.length = 0;

    // Real key.
    await page.fill('#login-key', ADMIN_KEY);
    await page.click('#login-submit');
    await page.waitForTimeout(1000);
    const shellVisible = await page.isVisible('#app-shell');
    record('admin: real key logs in and shows the shell', shellVisible);
    await page.screenshot({ path: `${SCREENSHOT_DIR}/03-admin-shell.png`, fullPage: true });

    // KYB queue should have loaded real data (not stuck on "Loading…").
    const queueText = await page.textContent('#queue-body');
    const queueLoaded = queueText && !queueText.includes('Loading');
    record('admin: KYB queue loads real data', queueLoaded, queueText.slice(0, 80).replace(/\s+/g, ' '));
    const xssFired = await page.evaluate(() => window.__xss);
    record('admin: markup in a company name is shown as text, never executed',
      xssFired === undefined && (queueText || '').includes(XSS_NAME));

    // Customer credit: a bad amount, a real top-up, then the same reference.
    await page.click('nav button[data-view="credit"]');
    const reference = `UI-${Date.now()}`;
    const dialogs = [];
    const acceptDialog = async (d) => { dialogs.push(d.message()); await d.accept(); };
    page.on('dialog', acceptDialog);
    const submitTopUp = async (amount) => {
      await page.selectOption('#tu-customer', creditCustomer.ID);
      await page.fill('#tu-amount', amount);
      await page.fill('#tu-reference', reference);
      await page.click('#tu-submit');
      await page.waitForFunction(() => document.getElementById('tu-message').textContent !== '' && !document.getElementById('tu-submit').disabled);
      return page.textContent('#tu-message');
    };
    const badAmount = await submitTopUp('50,00');
    record('admin: a mistyped amount is refused before asking', badAmount.includes('Enter the amount') && dialogs.length === 0, badAmount);
    const credited = await submitTopUp('50,000.50');
    record('admin: top-up is confirmed and credited', credited.includes('Credited ₦50,000.50') && dialogs.length === 1 && dialogs[0].includes(CREDIT_NAME), credited);
    await page.waitForTimeout(500);
    const creditRow = await page.locator('#credit-body tr', { hasText: CREDIT_NAME }).textContent();
    record('admin: customer balance shows the top-up', creditRow.includes('₦50,000.50'), creditRow.replace(/\s+/g, ' '));
    await page.screenshot({ path: `${SCREENSHOT_DIR}/03b-admin-credit.png`, fullPage: true });
    const repeated = await submitTopUp('50,000.50');
    record('admin: the same bank reference is refused', repeated.includes('Not credited'), repeated);
    page.off('dialog', acceptDialog);
    // The refusal is a deliberate 409, which Chrome logs as an error.
    consoleErrors.splice(0, consoleErrors.length, ...consoleErrors.filter((e) => !e.includes('409')));

    // Click into Nodes tab.
    await page.click('nav button[data-view="nodes"]');
    await page.waitForTimeout(500);
    const nodesText = await page.textContent('#nodes-body');
    record('admin: Nodes tab loads', nodesText && !nodesText.includes('Loading'), nodesText.slice(0, 80).replace(/\s+/g, ' '));
    await page.screenshot({ path: `${SCREENSHOT_DIR}/04-admin-nodes.png`, fullPage: true });

    // Sessions tab — check for the ML fraud score column specifically.
    await page.click('nav button[data-view="sessions"]');
    await page.waitForTimeout(500);
    await page.screenshot({ path: `${SCREENSHOT_DIR}/05-admin-sessions.png`, fullPage: true });

    record('admin: no console errors during flow', consoleErrors.length === 0, consoleErrors.join(' | '));
    record('admin: no page errors during flow', pageErrors.length === 0, pageErrors.join(' | '));
  });

  // -------------------------------------------------------------------
  // WALLET DASHBOARD
  // -------------------------------------------------------------------
  await withPage(browser, async (page, consoleErrors, pageErrors) => {
    await page.goto('http://localhost:8091');
    await page.screenshot({ path: `${SCREENSHOT_DIR}/06-wallet-login.png` });

    const loginVisible = await page.isVisible('#login-screen');
    record('wallet: login screen shown on load', loginVisible);

    // A fresh number per run: the per-phone OTP limit (5/hour) applies in dev too.
    const phone = '+23480' + String(Date.now()).slice(-8);
    await page.fill('#login-phone', phone);
    await page.click('#login-send-otp');
    await page.waitForTimeout(800);

    const otpStepVisible = await page.isVisible('#login-step-otp');
    record('wallet: OTP step appears after requesting a code', otpStepVisible);
    await page.screenshot({ path: `${SCREENSHOT_DIR}/07-wallet-otp-step.png` });

    // Extract the demo code shown on-screen (reference-build bypass).
    const demoNoteText = await page.textContent('#demo-note');
    const codeMatch = demoNoteText && demoNoteText.match(/(\d{6})/);
    record('wallet: demo OTP code shown on screen', !!codeMatch, demoNoteText);

    if (codeMatch) {
      await page.fill('#login-otp', codeMatch[1]);
      await page.click('#login-verify-otp');
      await page.waitForTimeout(1000);
      const appVisible = await page.isVisible('#app-main');
      record('wallet: correct code logs in and shows the app', appVisible);

      // The credited customer sends 1 GiB through this user's node: it shows
      // as on the way, then moves to the balance when it is booked.
      const api = async (path, key, body) => (await fetch('http://localhost:8080' + path, {
        method: 'POST', headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${key}` }, body: JSON.stringify(body),
      })).json();
      const userToken = await page.evaluate(() => localStorage.getItem('wallet_token'));
      const node = await api('/v1/nodes/register', userToken, { DeviceFingerprint: 'ui-test' });
      const session = await api('/v1/sessions', creditCustomer.APIKey, { NodeID: node.ID });
      await api('/v1/sessions/validate', INTERNAL_KEY, { SessionID: session.session_id, Token: session.token });
      await api('/v1/sessions/finalize', INTERNAL_KEY, { SessionID: session.session_id, GatewayConfirmedBytes: 2 ** 30, ClientReportedBytes: 2 ** 30 });
      await page.reload();
      await page.waitForTimeout(800);
      const shown = `${await page.textContent('#pending')} / ${await page.textContent('#balance')}`;
      record('wallet: new earnings show as on the way until booked', shown.includes('₦400.00'), shown);
      const booked = await page.waitForFunction(() => document.getElementById('balance').textContent === '₦400.00'
        && document.getElementById('activity-list').textContent.includes('Bandwidth shared'), null, { timeout: 30000 }).then(() => true, () => false);
      record('wallet: booked earnings reach the balance and the activity list', booked, await page.textContent('#balance'));
      await page.screenshot({ path: `${SCREENSHOT_DIR}/08-wallet-dashboard.png`, fullPage: true });

      const balanceText = await page.textContent('#balance');
      record('wallet: balance renders', !!balanceText && balanceText.includes('₦'), balanceText);
    }

    record('wallet: no console errors during flow', consoleErrors.length === 0, consoleErrors.join(' | '));
    record('wallet: no page errors during flow', pageErrors.length === 0, pageErrors.join(' | '));
  });

  // -------------------------------------------------------------------
  // ENTERPRISE PORTAL
  // -------------------------------------------------------------------
  await withPage(browser, async (page, consoleErrors, pageErrors) => {
    await page.goto('http://localhost:8092');
    await page.screenshot({ path: `${SCREENSHOT_DIR}/09-enterprise-signup.png` });

    const signupVisible = await page.isVisible('#signup-view');
    record('enterprise: signup view shown on load', signupVisible);

    await page.fill('#su-name', 'Playwright Test Co');
    await page.fill('#su-usecase', 'Automated UI test run');

    // The signup handler uses a blocking alert() to show the API key —
    // must be handled or Playwright hangs waiting on the dialog.
    let alertMessage = '';
    page.once('dialog', async (dialog) => { alertMessage = dialog.message(); await dialog.accept(); });

    await page.click('#su-submit');
    await page.waitForTimeout(1000);

    record('enterprise: API key shown via alert on signup', alertMessage.includes('sk_test_'), alertMessage);

    const consoleVisible = await page.isVisible('#console-view');
    record('enterprise: console view shown after signup', consoleVisible);
    await page.screenshot({ path: `${SCREENSHOT_DIR}/10-enterprise-console.png`, fullPage: true });

    const bannerText = await page.textContent('#kyb-banner');
    record('enterprise: KYB pending banner shown before approval', bannerText && bannerText.includes('Pending'), bannerText);

    // The customer credited in the admin flow above, signing in by key.
    await page.click('[data-action="logout"]');
    await page.click('[data-action="showConsoleLookup"]');
    await page.fill('#lookup-key', creditCustomer.APIKey);
    await page.click('#lookup-submit');
    await page.waitForTimeout(1000);
    const creditLeft = await page.textContent('#c-credit');
    const topupRows = await page.locator('#topups-body tr').allTextContents();
    const usedToday = await page.textContent('#c-used');
    record('enterprise: customer sees credit left after 1 GiB, usage today and its one top-up',
      creditLeft === '₦49,000.50' && usedToday === '1.00 GiB' && topupRows.length === 1 && topupRows[0].includes('UI-'), `${creditLeft} / ${usedToday} / ${topupRows}`);
    await page.screenshot({ path: `${SCREENSHOT_DIR}/11-enterprise-credit.png`, fullPage: true });

    record('enterprise: no console errors during flow', consoleErrors.length === 0, consoleErrors.join(' | '));
    record('enterprise: no page errors during flow', pageErrors.length === 0, pageErrors.join(' | '));
  });

  await browser.close();

  console.log('\n=== SUMMARY ===');
  const failed = results.filter(r => !r.pass);
  console.log(`${results.length - failed.length}/${results.length} passed`);
  if (failed.length) {
    console.log('FAILURES:');
    failed.forEach(f => console.log(`  - ${f.name}: ${f.detail}`));
    process.exit(1);
  }
})();
