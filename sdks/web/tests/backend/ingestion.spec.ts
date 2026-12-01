/**
 * The web SDK against the real m-Seismo backend (not the mock receiver).
 *
 * The mock receiver lets the other suites play outages on demand; these
 * tests check that the SDK and the backend actually agree: CORS from another
 * origin, the multipart format, the key, and what gets stored.
 */
import { expect, test } from '@playwright/test';
import type { APIRequestContext, Page } from '@playwright/test';

const BACKEND = (process.env['BACKEND_URL'] ?? 'http://localhost:8080').replace(/\/$/, '');
const API = `${BACKEND}/api/v1`;

const PNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==',
  'base64',
);

interface Session {
  token: string;
  appId: string;
  key: string;
}

interface Summary {
  report_id: string;
  trigger: string;
}

/** A new owner, a web app and an SDK key, so each test starts empty. */
async function newApp(request: APIRequestContext): Promise<Session> {
  const run = `${Date.now()}${Math.floor(Math.random() * 1e6)}`;
  const owner = await request.post(`${API}/auth/register`, {
    data: { email: `web-e2e-${run}@example.com`, password: `pw-${run}-long-enough`, name: 'Web e2e' },
  });
  expect(owner.status(), await owner.text()).toBe(201);
  const token = ((await owner.json()) as { token: { access_token: string } }).token.access_token;
  const auth = { Authorization: `Bearer ${token}` };

  const app = await request.post(`${API}/apps`, {
    headers: auth,
    data: { name: `Web e2e ${run}`, platform: 'web', bundle_id: `example.com/${run}` },
  });
  expect(app.status(), await app.text()).toBe(201);
  const appId = ((await app.json()) as { id: string }).id;

  const key = await request.post(`${API}/apps/${appId}/keys`, { headers: auth });
  expect(key.status(), await key.text()).toBe(201);
  return { token, appId, key: ((await key.json()) as { secret: string }).secret };
}

async function openPage(page: Page, key: string): Promise<void> {
  const query = new URLSearchParams({ endpoint: `${API}/reports`, key });
  await page.goto(`/backend.html?${query.toString()}`);
}

async function listReports(request: APIRequestContext, s: Session): Promise<Summary[]> {
  const res = await request.get(`${API}/apps/${s.appId}/reports`, {
    headers: { Authorization: `Bearer ${s.token}` },
  });
  expect(res.ok(), await res.text()).toBe(true);
  return ((await res.json()) as { reports: Summary[] }).reports;
}

async function waitForReports(request: APIRequestContext, s: Session, count: number): Promise<Summary[]> {
  let reports: Summary[] = [];
  await expect
    .poll(async () => (reports = await listReports(request, s)).length, { timeout: 15_000 })
    .toBe(count);
  return reports;
}

async function getPayload(request: APIRequestContext, s: Session, reportId: string): Promise<Record<string, any>> {
  const res = await request.get(`${API}/apps/${s.appId}/reports/${reportId}`, {
    headers: { Authorization: `Bearer ${s.token}` },
  });
  expect(res.ok(), await res.text()).toBe(true);
  return ((await res.json()) as { payload: Record<string, any> }).payload;
}

/** File names in the report's zip bundle, read from its central directory. */
async function bundleFiles(request: APIRequestContext, s: Session, reportId: string): Promise<string[]> {
  const res = await request.get(`${API}/apps/${s.appId}/reports/${reportId}/bundle`, {
    headers: { Authorization: `Bearer ${s.token}` },
  });
  expect(res.ok(), await res.text()).toBe(true);
  const zip = await res.body();
  const names: string[] = [];
  for (let i = zip.indexOf('PK\x01\x02'); i >= 0; i = zip.indexOf('PK\x01\x02', i + 4)) {
    const length = zip.readUInt16LE(i + 28);
    names.push(zip.subarray(i + 46, i + 46 + length).toString('utf8'));
  }
  return names;
}

test.beforeAll(async ({ request }) => {
  const res = await request.get(`${BACKEND}/healthz`).catch(() => null);
  expect(res?.ok(), `no backend at ${BACKEND}: start it with make web-e2e-backend`).toBe(true);
});

test('a report from the form, with a screenshot, is stored by the backend', async ({ page, request }) => {
  const s = await newApp(request);
  await openPage(page, s.key);

  await page.getByTestId('open-form').click();
  await page.getByTestId('mseismo-description').fill('Checkout button does nothing, mail me at jane@example.com');
  await page
    .getByTestId('mseismo-screenshot')
    .setInputFiles({ name: 'shot.png', mimeType: 'image/png', buffer: PNG });
  await page.getByTestId('mseismo-send').click();
  await expect(page.getByTestId('event-log')).toContainText('sdk event: submit:success');

  const [summary] = await waitForReports(request, s, 1);
  expect(summary!.trigger).toBe('manual');

  const payload = await getPayload(request, s, summary!.report_id);
  expect(payload['platform']).toBe('web');
  expect(payload['environment']).toBe('e2e');
  expect(payload['release']).toMatchObject({ version: '1.2.3' });
  expect(payload['user_input']['description']).toContain('Checkout button does nothing');
  expect(payload['user_input']['description']).not.toContain('jane@example.com');

  const files = await bundleFiles(request, s, summary!.report_id);
  expect(files.some((name) => /\.(png|jpe?g)$/.test(name)), `bundle: ${files.join(', ')}`).toBe(true);
});

test('an exception caught by the app is stored as a non-fatal crash', async ({ page, request }) => {
  const s = await newApp(request);
  await openPage(page, s.key);

  await page.evaluate(() => {
    const capture = (window as unknown as { captureException: (e: unknown) => void }).captureException;
    capture(new TypeError('cart is undefined'));
  });

  const [summary] = await waitForReports(request, s, 1);
  expect(summary!.trigger).toBe('non_fatal');
  const payload = await getPayload(request, s, summary!.report_id);
  expect(payload['crash']).toMatchObject({ type: 'TypeError', reason: 'cart is undefined' });
});

test('a wrong key is refused and nothing is stored', async ({ page, request }) => {
  const s = await newApp(request);
  await openPage(page, 'msk_not_a_real_key');

  await page.getByTestId('open-form').click();
  await page.getByTestId('mseismo-description').fill('Sent with a wrong key');
  await page.getByTestId('mseismo-send').click();
  await expect(page.getByTestId('event-log')).toContainText('sdk event: submit:failure status=401');

  expect(await listReports(request, s)).toHaveLength(0);
});
