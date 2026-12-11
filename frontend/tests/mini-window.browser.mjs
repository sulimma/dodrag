// Real layout check for the compact task row and for switching surfaces during a native resize.
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { createServer } from 'vite';

const server = await createServer({ server: { host: '127.0.0.1', port: 5198, strictPort: true, hmr: false } });
await server.listen();
let browser;
try {
  browser = await chromium.launch({ executablePath: process.env.DODRAG_TEST_CHROMIUM });
  const page = await browser.newPage({ viewport: { width: 320, height: 142 } });
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', error => errors.push(String(error)));
  await page.addInitScript(() => {
    const timestamp = new Date(Date.now() - 60_000).toISOString();
    const taskId = '26-101';
    const events = [
      { type: 'TASK_CREATED', payload: {
        taskId, title: 'SSD-Bauform mit Oliver besprechen und passende Adapter vergleichen',
        configuredStart: timestamp, createdAt: timestamp,
      } },
      { type: 'PROJECT_SAVED', payload: {
        projectId: 'chrono', code: 'CHRONO', color: '#338899', summary: '', description: '',
      } },
      { type: 'PROJECT_MEMBER_SET', payload: { taskId, projectId: 'chrono', assigned: true } },
    ].map((event, index) => ({ ...event, seq: index + 1, id: String(index + 1), timestamp, undone: false }));
    const settings = { databaseReady: true, activeDatabasePath: 'fixture.db', autostart: false, uiLanguage: 'de',
      knownDatabases: [{ name: 'Fixture', path: 'fixture.db', exists: true, isDemo: false }] };
    const subscribers = new Map();
    window.requestPaint = () => subscribers.get('window:restore-paint')('window:restore-painted:test', 1280, 780);
    window.runtime = { EventsEmit(name) { window.paintConfirmation = name; }, EventsOn(name, callback) {
      subscribers.set(name, callback);
      return () => subscribers.delete(name);
    } };
    window.go = { main: { App: {
      GetSettings: async () => settings,
      GetEvents: async () => events,
      GetWindowMode: async () => 'mini',
      GetWindowMaximized: async () => false,
      SetEditorReady: async () => {},
      UpdateMiniModeHeight: async () => {},
      SetWindowMode: mode => new Promise(resolve => {
        window.finishRestore = () => {
          subscribers.get('window:mode-changed')?.(mode, 1);
          resolve(mode);
        };
      }),
    } } };
  });
  await page.goto('http://127.0.0.1:5198/');
  const row = page.locator('[data-mini-task-id="26-101"]');
  const title = row.getByRole('button', { name: /SSD-Bauform/ });
  const label = row.getByRole('button', { name: 'CHRONO' });
  const action = row.getByRole('button', { name: 'Als erledigt markieren', includeHidden: true });
  await row.waitFor();

  const idleTitleWidth = await title.evaluate(element => element.getBoundingClientRect().width);
  assert.equal(await action.evaluate(element => element.getBoundingClientRect().width), 0);
  assert.ok(await label.evaluate(element => {
    const chip = element.getBoundingClientRect(), labels = element.parentElement.getBoundingClientRect();
    return chip.left >= labels.left - 1 && chip.right <= labels.right + 1;
  }), 'the idle project label fits in its visible strip');
  await row.hover();
  await action.waitFor({ state: 'visible' });
  assert.ok(await title.evaluate(element => element.getBoundingClientRect().width) < idleTitleWidth);
  await page.mouse.move(0, 0);
  await action.waitFor({ state: 'hidden' });
  assert.equal(await title.evaluate(element => element.getBoundingClientRect().width), idleTitleWidth);
  await row.focus();
  await action.waitFor({ state: 'visible' });
  console.log('PASS: idle labels fit, titles reclaim space, and mouse or keyboard focus reveals actions');

  const sidebar = page.getByRole('complementary', { name: 'Wiedervorlage', includeHidden: true });
  const main = page.locator('main');
  const mainVisible = () => main.evaluate(element => element.checkVisibility({ opacityProperty: true, visibilityProperty: true }));
  await title.click();
  await page.waitForFunction(() => typeof window.finishRestore === 'function');
  assert.ok(await row.isVisible());
  assert.equal(await mainVisible(), false, 'the compact window never presents the destination layout before it is covered');
  await page.evaluate(() => window.requestPaint());
  await page.setViewportSize({ width: 720, height: 430 });
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  assert.equal(await page.evaluate(() => window.paintConfirmation), undefined, 'an intermediate WebView size cannot start the compositor animation');
  assert.ok(await row.isVisible());
  assert.equal(await mainVisible(), false, 'the destination layout is prepared only at its final size');
  await page.setViewportSize({ width: 1280, height: 780 });
  await page.waitForFunction(() => window.paintConfirmation === 'window:restore-painted:test');
  assert.equal(await row.count(), 0);
  assert.equal(await mainVisible(), true);
  await page.mouse.move(0, 0);
  const pixelsBefore = await page.screenshot();
  const before = await Promise.all([main.boundingBox(), sidebar.boundingBox()]);
  await page.evaluate(() => window.finishRestore());
  await page.waitForFunction(() => document.querySelector('main').checkVisibility({ opacityProperty: true, visibilityProperty: true }));
  await row.waitFor({ state: 'detached' });
  await page.waitForFunction(() => !document.querySelector('main').closest('[inert]'));
  const listBounds = await main.boundingBox();
  const sidebarBounds = await sidebar.boundingBox();
  assert.deepEqual([listBounds, sidebarBounds], before);
  assert.ok(pixelsBefore.equals(await page.screenshot()), 'the final animated frame matches the interactive window');
  assert.ok(listBounds.width > 0 && listBounds.x + listBounds.width <= sidebarBounds.x + 1);
  assert.ok((await page.locator('[data-task-detail-panel] header').innerText()).includes('SSD-Bauform'));
  assert.deepEqual(errors, []);
  console.log('PASS: delayed WebView resize gates the compositor animation and handoff preserves the final pixels');
} finally {
  await browser?.close();
  await server.close();
}
