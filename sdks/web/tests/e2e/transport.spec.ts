import { expect, test } from '@playwright/test';
import { pageUrl, storedReports } from './wire';

const RECEIVER = 'http://localhost:4010';
const ENDPOINT = `${RECEIVER}/api/reports`;
const APP_ORIGIN = 'http://localhost:5173';

test.beforeEach(async ({ page, request }) => {
  await request.post(`${RECEIVER}/__reset`);
  await page.goto('/');
});

test('A: sending a test report stores a valid report on the receiver', async ({
  page,
  request,
}) => {
  // Reset assertion baseline.
  const before = await (await request.get(`${RECEIVER}/__reports`)).json();
  expect(before.count).toBe(0);

  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText(
    'send test report: ok status=202',
  );

  const stored = await storedReports(request);
  expect(stored.count).toBe(1);
  const report = stored.reports[0]!;
  expect(report.schema_version).toBe(1);
  expect(report.platform).toBe('web');
  expect(report.trigger).toBe('manual');
  expect(report.sdk.name).toBe('m-seismo-web');
  expect(report.id).toMatch(/^[0-9a-f-]{36}$/);
  expect(report.user_input?.description).toContain('m-Seismo test app');
  expect(report.crash).toBeUndefined();
  expect(report.screenshot).toBeNull();
  expect(pageUrl(report)).toContain('localhost:5173');
  expect(Number.isNaN(Date.parse(report.occurred_at))).toBe(false);
});

test('B: fail500 mode is logged and the page stays usable', async ({
  page,
  request,
}) => {
  const mode = await request.post(`${RECEIVER}/__mode`, {
    data: { mode: 'fail500' },
  });
  expect(mode.ok()).toBe(true);

  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText(
    'send test report: failed kind=http status=500',
  );

  // Nothing was stored, and the page is still interactive.
  const stored = await (await request.get(`${RECEIVER}/__reports`)).json();
  expect(stored.count).toBe(0);

  await page.getByTestId('theme-toggle').click();
  await expect(page.getByTestId('event-log')).toContainText('theme set to');
});

test('C: the browser sends a real cross-origin request', async ({
  page,
  request,
}) => {
  const [response] = await Promise.all([
    page.waitForResponse(
      (r) => r.url() === ENDPOINT && r.request().method() === 'POST',
    ),
    page.getByTestId('send-report').click(),
  ]);

  expect(response.status()).toBe(202);
  // The CORS header proves the cross-origin response was accepted by the browser.
  expect(response.headers()['access-control-allow-origin']).toBe(APP_ORIGIN);

  // A multipart POST without an SDK key is a simple request: no preflight.
  // With a key, the Authorization header makes the browser send one.
  const stats = await (await request.get(`${RECEIVER}/__stats`)).json();
  expect(stats.storedCount).toBe(1);
});

test('D: duplicate report ID is not stored twice (idempotency)', async ({
  request,
}) => {
  const report = {
    schema_version: 1,
    id: '0192A5F0-7C3E-7D4A-9B1E-3F6A2C8D4E51',
    installation_id: '5b8f2c1e-9a4d-4e7b-8c3f-1d2e6a9b0c47',
    session_id: 's-1',
    occurred_at: new Date().toISOString(),
    platform: 'web',
    sdk: { name: 'm-seismo-web', version: '0.0.0' },
    environment: 'production',
    release: { version: '1', build: '1' },
    trigger: 'manual',
    device: { os_name: 'macOS', os_version: 'unknown', model: 'browser' },
  };
  const send = (id: string) =>
    request.post(ENDPOINT, {
      multipart: {
        report: { name: 'report.json', mimeType: 'application/json', buffer: Buffer.from(JSON.stringify({ ...report, id })) },
      },
    });

  const first = await send(report.id);
  expect(first.status()).toBe(202);
  // The same ID in another case is the same report.
  const second = await send(report.id.toLowerCase());
  expect(second.status()).toBe(202);

  const stored = await storedReports(request);
  expect(stored.count).toBe(1);
});

test('D2: a body that is not multipart is refused like the backend does', async ({ request }) => {
  const response = await request.post(ENDPOINT, { data: { schema_version: 1 } });
  expect(response.status()).toBe(400);
  expect((await response.json()).code).toBe('invalid_request');
});

test('E: the report endpoint rejects a wrong method with 405 (not a bare 404)', async ({
  request,
}) => {
  const response = await request.get(ENDPOINT);
  expect(response.status()).toBe(405);
  expect(response.headers()['allow']).toBe('POST, OPTIONS');
});
