import { expect, test } from '@playwright/test';
import { pageUrl, storedReports } from './wire';

const RECEIVER = 'http://localhost:4010';

async function setMode(
  request: import('@playwright/test').APIRequestContext,
  mode: string,
): Promise<void> {
  const response = await request.post(`${RECEIVER}/__mode`, { data: { mode } });
  expect(response.ok()).toBe(true);
}

test.beforeEach(async ({ page, request }) => {
  await request.post(`${RECEIVER}/__reset`);
  await page.goto('/');
});

test('A: a report carries the full automatic context', async ({ page, request }) => {
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText(
    'send test report: ok status=202',
  );

  const stored = await storedReports(request);
  expect(stored.count).toBe(1);
  const report = stored.reports[0]!;

  expect(pageUrl(report)).toContain('localhost:5173');
  expect(Number.isNaN(Date.parse(report.occurred_at))).toBe(false);
  // Browser name and version, e.g. "Chrome 140".
  expect(report.device.model).toMatch(/\S+ \S+/);
  expect(report.device.os_name).not.toBe('unknown');
  expect(['portrait', 'landscape']).toContain(report.device.orientation);
  expect(report.device.locale).toBeTruthy();
  expect(report.release).toEqual({ version: '0.0.0', build: '0.0.0' });
  expect(report.environment).toBe('test-app');

  // The raw user agent must never leak.
  expect(JSON.stringify(report)).not.toMatch(/Mozilla\/5\.0/);
});

test('B: URL secrets are redacted while ordinary query params survive', async ({
  page,
  request,
}) => {
  await page.getByTestId('context-lab-navigate').click();
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText(
    'send test report: ok status=202',
  );

  const stored = await storedReports(request);
  const url = pageUrl(stored.reports[0]!) ?? '';

  expect(url).toContain('token=[REDACTED]');
  expect(url).toContain('email=[REDACTED]');
  expect(url).toContain('utm_source=docs');
  // The fragment and the raw secret values are gone.
  expect(url).not.toContain('fake-secret-123');
  expect(url).not.toContain('a@b.c');
  expect(url).not.toContain('#section');
});

test('C: application metadata is present with config and omitted without it', async ({
  page,
  request,
}) => {
  // Initial init (page load) configured appVersion/environment.
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText('ok status=202');

  // Re-init without any application metadata.
  await page.getByTestId('context-lab-reinit-no-meta').click();
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText(
    'send test report: ok status=202',
  );

  const stored = await storedReports(request);
  expect(stored.count).toBe(2);
  expect(stored.reports[0]!.release.version).toBe('0.0.0');
  expect(stored.reports[0]!.environment).toBe('test-app');
  // Without metadata, the required fields get neutral values.
  expect(stored.reports[1]!.release).toEqual({ version: 'unknown', build: 'unknown' });
  expect(stored.reports[1]!.environment).toBe('production');
});

test('D: context is collected fresh at submit time, after init', async ({
  page,
  request,
}) => {
  // The page was already initialised by load; update the URL afterwards.
  await page.getByTestId('context-lab-navigate').click();
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText('ok status=202');

  const stored = await storedReports(request);
  // If context were captured at init, the token-bearing URL would be missing.
  expect(pageUrl(stored.reports[0]!)).toContain('token=[REDACTED]');
});

test('E: the orientation follows the current window size', async ({ page, request }) => {
  await page.setViewportSize({ width: 1024, height: 640 });
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText('ok status=202');

  await page.setViewportSize({ width: 400, height: 800 });
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText(/ok status=202[\s\S]*ok status=202/);

  const stored = await storedReports(request);
  expect(stored.reports.map((report) => report.device.orientation)).toEqual(['landscape', 'portrait']);
});

test('F: a retry keeps the report ID and re-collects the context', async ({
  page,
  request,
}) => {
  await setMode(request, 'fail500');

  await page.getByTestId('context-lab-navigate').click();
  await page.getByTestId('open-form').click();
  await page.getByTestId('mseismo-description').fill('retry with fresh context');
  await page.getByTestId('mseismo-send').click();
  await expect(page.getByTestId('event-log')).toContainText('sdk event: submit:failure');

  await setMode(request, 'ok');
  // Change the URL between attempts to prove context is re-sampled on retry.
  // (The modal overlay blocks page buttons, so drive history directly.)
  await page.evaluate(() => history.replaceState(null, '', location.pathname));
  await page.getByTestId('mseismo-send').click();
  await expect(page.getByTestId('event-log')).toContainText('sdk event: submit:success');

  const logText = await page.getByTestId('event-log').innerText();
  const ids = [...logText.matchAll(/submit:start id=([0-9a-f-]+)/gi)].map((m) => m[1]);
  expect(ids.length).toBeGreaterThanOrEqual(2);
  expect(ids[1]).toBe(ids[0]);

  const stored = await storedReports(request);
  expect(stored.count).toBe(1);
  const url = pageUrl(stored.reports[0]!) ?? '';
  expect(url).toContain('localhost:5173');
  expect(url).not.toContain('token');
});
