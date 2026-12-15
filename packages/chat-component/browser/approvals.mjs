import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createRequire } from 'node:module';
import { dirname, join, resolve } from 'node:path';
import { createInterface } from 'node:readline';
import { fileURLToPath } from 'node:url';
import { test } from 'node:test';
import { createServer } from 'vite';

const root = dirname(fileURLToPath(import.meta.url));
const prefix = process.env.APPROVAL_BROWSER_PREFIX ?? '/tmp/netapp-approval-browser';
const fixtureRequire = createRequire(join(prefix, 'package.json'));
const { chromium } = fixtureRequire('playwright');
const released = dirname(fixtureRequire.resolve('@edjbarron/netapp-chat-component'));
assert.equal(fixtureRequire(join(released, '../package.json')).version, '0.6.1');
const current = resolve(root, '../dist');

async function setup(t, useReleasedUI, useReleasedBackend) {
  const command = join(prefix, useReleasedBackend ? 'backend-v040' : 'backend-current');
  const child = spawn(command, { stdio: ['ignore', 'pipe', 'inherit'] });
  t.after(() => child.kill());
  const stdout = createInterface({ input: child.stdout });
  const [target] = await Promise.race([
    once(stdout, 'line'),
    once(child, 'exit').then(([code]) => { throw new Error(`Backend fixture exited: ${code}`); }),
  ]);
  const component = useReleasedUI ? released : current;
  const dev = await createServer({
    configFile: false,
    root,
    cacheDir: join(prefix, `vite-${useReleasedUI ? '061' : 'current'}`),
    esbuild: { jsx: 'automatic' },
    resolve: {
      alias: {
        'approval-component': join(component, 'index.js'),
        'approval-component-styles': join(component, 'styles.css'),
      },
      dedupe: ['react', 'react-dom', '@mantine/core', '@mantine/hooks', '@mantine/charts'],
    },
    server: {
      host: '127.0.0.1', port: 0,
      fs: { allow: [resolve(root, '..'), prefix] },
      proxy: { '/chat': target, '/ai': target, '/fixture/': target },
    },
  });
  await dev.listen();
  t.after(() => dev.close());
  const browser = await chromium.launch({ executablePath: process.env.APPROVAL_CHROMIUM });
  t.after(() => browser.close());
  const page = await browser.newPage({ baseURL: dev.resolvedUrls.local[0], viewport: { width: 1200, height: 900 } });
  page.setDefaultTimeout(10_000);
  page.on('pageerror', (error) => t.diagnostic(error.stack));
  page.on('console', (msg) => {
    if (msg.type() === 'error') t.diagnostic(msg.text());
  });
  const requests = [];
  page.on('request', (req) => {
    if (/\/chat\/(approve|deny)$/.test(req.url())) requests.push(req);
  });
  await page.goto(dev.resolvedUrls.local[0]);
  // Use localhost through the same Vite proxy as the actual component.
  const calls = async () => (await (await page.request.get('/fixture/calls')).json()).calls;
  const ask = async (text, heading, holdEnter = false) => {
    const composer = page.locator('textarea').first();
    await composer.fill(text);
    if (holdEnter) await page.keyboard.down('Enter');
    else await composer.press('Enter');
    const dialog = page.getByRole('dialog', { name: heading, exact: true });
    await dialog.waitFor();
    return dialog;
  };
  return { page, requests, calls, ask };
}

for (const releasedUI of [true, false]) {
  test(releasedUI ? 'released npm 0.6.1 UI ↔ new backend' : 'new UI ↔ released v0.4.0 backend', { timeout: 60_000 }, async (t) => {
    const { ask, calls, page, requests } = await setup(t, releasedUI, !releasedUI);
    const dialog = await ask('delete volume', releasedUI ? 'Confirm Action' : 'Review tool action');
    assert.equal(await calls(), 0);
    await dialog.getByRole('button', { name: releasedUI ? 'Confirm' : 'Approve action', exact: true }).click();
    await dialog.waitFor({ state: 'hidden' });
    await page.getByText('Fixture turn completed.').waitFor();
    assert.equal(await calls(), 1);
    assert.equal(requests.length, 1);
    assert.deepEqual(Object.keys(requests[0].postDataJSON()), ['approval_id']);
    assert.equal(await page.getByText(/Approval recorded/).count(), 0);
    const update = await ask('update volume', releasedUI ? 'Confirm Action' : 'Review tool action');
    await update.getByRole('button', { name: 'Cancel' }).click();
    await update.waitFor({ state: 'hidden' });
    await page.getByText('Fixture turn completed.').nth(1).waitFor();
    assert.equal(await calls(), 1);
    assert.equal(requests.length, 2);
    assert.match(requests[1].url(), /\/chat\/deny$/);
    assert.deepEqual(Object.keys(requests[1].postDataJSON()), ['approval_id']);
    assert.equal(await page.getByText(/Denial recorded/).count(), 0);
  });
}

test('new UI ↔ new backend: deliberate decisions, failed and lost submission recovery, reload', { timeout: 60_000 }, async (t) => {
  const { ask, calls, page, requests } = await setup(t, false, false);
  const dialog = await ask('delete volume', 'Delete volume fixture-volume-1 on fixture-array-1', true);
  await page.waitForFunction(() => document.activeElement?.textContent?.trim() === 'Cancel');
  await page.keyboard.down('Enter'); // held key repeats after the focus moved
  await page.keyboard.up('Enter');
  await page.keyboard.press('Escape');
  await page.mouse.click(10, 10); // outside the modal
  assert.equal(await dialog.isVisible(), true);
  assert.equal(requests.length, 0);
  assert.equal(await calls(), 0);

  let attempts = 0;
  await page.route('**/chat/approve', async (route) => {
    attempts += 1;
    if (attempts === 1) {
      await route.fulfill({ status: 503, body: 'fixture unavailable' });
    } else {
      assert.equal((await route.fetch()).status(), 200);
      await route.abort(); // decision committed but browser lost the HTTP response
    }
  });
  const approve = dialog.getByRole('button', { name: 'Delete volume', exact: true });
  await approve.click();
  await dialog.getByRole('alert').getByText(/Could not confirm your decision/).waitFor();
  assert.equal(await dialog.getByRole('button', { name: 'Cancel' }).isEnabled(), true);
  assert.equal(await page.getByText(/Approval recorded/).count(), 0);
  assert.equal(await calls(), 0);
  await approve.click();
  await dialog.waitFor({ state: 'hidden' });
  const receipt = page.getByText('Approval recorded: Delete volume fixture-volume-1 on fixture-array-1');
  await receipt.waitFor();
  await page.getByText(/fixture rejected the deletion/).waitFor();
  assert.equal(await receipt.count(), 1);
  assert.equal(await calls(), 1);
  assert.deepEqual(requests[1].postDataJSON(), requests[0].postDataJSON());
  assert.equal(requests[1].postDataJSON().approval_protocol, 'receipts-v1');
  assert.equal(requests[1].postDataJSON().tool_call_id, 'fixture-call-1');
  await page.getByText(/Decision only.*fixture operator.*fixture-eseries/).waitFor();

  await page.getByText('Fixture turn completed.').waitFor();
  await page.waitForFunction(() => Object.keys(sessionStorage).some((key) => key.startsWith('chat-component-history:') &&
    sessionStorage.getItem(key).includes('approvalReceipt')));
  const retained = await page.evaluate(() => {
    const key = Object.keys(sessionStorage).find((key) => key.startsWith('chat-component-history:'));
    const storage = sessionStorage.getItem(key);
    // Simulate reload with a stale local transcript, before it received the
    // decision. The receipt must be recovered from the real session.
    const data = JSON.parse(storage);
    data.messages = data.messages.filter((message) => !message.approvalReceipt);
    sessionStorage.setItem(key, JSON.stringify(data));
    return storage;
  });
  assert.equal(retained.includes('FIXTURE_SECRET'), false);
  await page.reload();
  await receipt.waitFor();
  await page.getByText('delete volume', { exact: true }).waitFor();
  assert.equal(await receipt.count(), 1);
  const recovered = page.waitForResponse('**/chat/approval-receipts?*');
  await page.reload();
  assert.equal((await recovered).status(), 200); // local + fetched receipt converge
  await receipt.waitFor();
  assert.equal(await receipt.count(), 1);

  const update = await ask('update volume', 'Update volume fixture-volume-1 on fixture-array-1');
  await update.getByRole('button', { name: 'Cancel' }).click();
  await page.getByText('Denial recorded: Update volume fixture-volume-1 on fixture-array-1').waitFor();
  assert.equal(await calls(), 1);
  const unknown = await ask('other operation', 'Review potentially destructive action');
  await unknown.getByText(/may make destructive changes/).waitFor();
  assert.equal(await unknown.getByRole('button', { name: /delete/i }).count(), 0);
  await unknown.getByRole('button', { name: 'Cancel' }).click();
  await page.getByText('Denial recorded: modify_volume').waitFor();
  assert.equal(await calls(), 1);
});
