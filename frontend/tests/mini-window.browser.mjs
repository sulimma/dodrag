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
    window.runtime = { EventsOn(name, callback) {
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

  const miniWidth = await row.evaluate(element => element.getBoundingClientRect().width);
  const main = page.locator('main');
  const mainVisible = () => main.evaluate(element => element.checkVisibility({ opacityProperty: true, visibilityProperty: true }));
  await title.click();
  await page.waitForFunction(() => typeof window.finishRestore === 'function');
  for (const viewport of [{ width: 420, height: 210 }, { width: 720, height: 430 }, { width: 1280, height: 780 }]) {
    await page.setViewportSize(viewport);
    assert.equal(await row.evaluate(element => element.getBoundingClientRect().width), miniWidth);
    assert.equal(await mainVisible(), false);
  }
  await page.evaluate(() => window.finishRestore());
  await page.waitForFunction(() => document.querySelector('main').checkVisibility({ opacityProperty: true, visibilityProperty: true }));
  await row.waitFor({ state: 'detached' });
  const sidebar = page.getByRole('complementary', { name: 'Wiedervorlage' });
  const listBounds = await main.boundingBox();
  const sidebarBounds = await sidebar.boundingBox();
  assert.ok(listBounds.width > 0 && listBounds.x + listBounds.width <= sidebarBounds.x + 1);
  assert.ok((await page.locator('[data-task-detail-panel] header').innerText()).includes('SSD-Bauform'));
  assert.deepEqual(errors, []);
  console.log('PASS: compact layout holds through resize, then list, details and sidebar appear together');
} finally {
  await browser?.close();
  await server.close();
}
