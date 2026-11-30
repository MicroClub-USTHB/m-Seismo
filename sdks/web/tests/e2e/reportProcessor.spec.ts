import { expect, test, type APIRequestContext } from '@playwright/test';
import { RECEIVER, storedReports, type StoredReport } from './wire';

async function reports(request: APIRequestContext): Promise<{ count: number; reports: StoredReport[] }> {
  return storedReports(request);
}

async function stats(request: APIRequestContext): Promise<{
  storedCount: number;
  byTrigger: Record<string, number>;
}> {
  return (await (await request.get(`${RECEIVER}/__stats`)).json()) as {
    storedCount: number;
    byTrigger: Record<string, number>;
  };
}

function logText(report: StoredReport): string {
  return (report.logs ?? []).map((line) => line.message).join('\n');
}

async function submitForm(page: import('@playwright/test').Page, text: string): Promise<void> {
  await page.getByTestId('mseismo-description').fill(text);
  await page.getByTestId('mseismo-send').click();
  await expect(page.getByTestId('event-log')).toContainText('sdk event: submit:success');
}

test.beforeEach(async ({ page, request }) => {
  await request.post(`${RECEIVER}/__reset`);
  await page.goto('/');
});

test('A: a manual form report is sent as a manual report in schema version 1', async ({
  page,
  request,
}) => {
  await page.getByTestId('rp-open-form').click();
  await submitForm(page, 'processor lab manual report');

  const stored = await reports(request);
  expect(stored.count).toBe(1);
  const report = stored.reports[0]!;
  expect(report.schema_version).toBe(1);
  expect(report.trigger).toBe('manual');
  expect(report.auto_submitted).toBe(false);
  expect(report.user_input?.description).toBe('processor lab manual report');
  expect(report.crash).toBeUndefined();
});

test('B: a manual report made after an error carries the error', async ({
  page,
  request,
}) => {
  // Disable captured sending so only the manual report is stored.
  await page.getByTestId('rp-reinit-no-capture').click();
  await page.getByTestId('rp-seed-error-then-form').click();
  await submitForm(page, 'it broke right before I reported');

  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const report = (await reports(request)).reports[0]!;
  expect(report.trigger).toBe('manual');
  expect(report.consent).toBe('given');
  expect(report.crash?.stack_trace.length).toBeGreaterThan(0);
});

test('C: autoReport=errors sends an uncaught error as a non-fatal crash', async ({
  page,
  request,
}) => {
  await page.getByTestId('rp-reinit-auto-errors').click();
  await page.getByTestId('rp-uncaught').click();

  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const report = (await reports(request)).reports[0]!;
  expect(report.trigger).toBe('non_fatal');
  expect(report.auto_submitted).toBe(true);
  expect(report.consent).toBe('not_required');
  expect(report.user_input).toBeUndefined();
  expect(report.crash?.reason).toContain('automatic uncaught error');
});

test('D: autoReport=off does not send automatically', async ({ page, request }) => {
  await page.getByTestId('rp-uncaught').click();
  await page.waitForTimeout(500);
  expect((await reports(request)).count).toBe(0);
});

test('E: captureException is sent with its context and secrets scrubbed', async ({
  page,
  request,
}) => {
  await page.getByTestId('rp-capture-exception').click();

  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const report = (await reports(request)).reports[0]!;
  expect(report.trigger).toBe('non_fatal');
  expect(logText(report)).toContain('"feature":"checkout"');
  expect(logText(report)).toContain('"token":"[REDACTED]"');
  expect(JSON.stringify(report)).not.toContain('super-secret-token-value-1234567890');
});

test('F: captureMessage is sent with the message', async ({ page, request }) => {
  await page.getByTestId('rp-capture-message').click();

  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const report = (await reports(request)).reports[0]!;
  expect(report.auto_submitted).toBe(true);
  expect(report.crash?.type).toBe('Message');
  expect(report.crash?.reason).toContain('captured message');
});

test('G: repeats inside the window are deduped, then counted on the next send', async ({
  page,
  request,
}) => {
  // Tiny window (5s) + generous caps so the second burst re-sends.
  await page.getByTestId('rp-reinit-small-limits').click();

  await page.getByTestId('rp-repeat-10').click();
  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const first = (await reports(request)).reports[0]!;
  expect(logText(first)).not.toContain('times since it was last reported');

  // After the window closes, the next occurrence is sent and reports the
  // accumulated count (10 previous + this one).
  await page.waitForTimeout(5_500);
  await page.getByTestId('rp-repeat-10').click();
  await expect.poll(async () => (await reports(request)).count).toBe(2);
  const second = (await reports(request)).reports[1]!;
  expect(second.crash?.reason).toBe(first.crash?.reason);
  expect(logText(second)).toContain('This error happened 11 times since it was last reported.');
});

test('H: the same message from two code paths is sent twice', async ({
  page,
  request,
}) => {
  await page.getByTestId('rp-two-paths').click();

  await expect.poll(async () => (await reports(request)).count).toBe(2);
  const [one, two] = (await reports(request)).reports;
  expect(one!.crash?.reason).toBe(two!.crash?.reason);
  expect(one!.crash?.stack_trace).not.toEqual(two!.crash?.stack_trace);
});

test('I: five different messages produce five reports', async ({ page, request }) => {
  await page.getByTestId('rp-different-messages').click();

  await expect.poll(async () => (await reports(request)).count).toBe(5);
  const types = new Set((await reports(request)).reports.map((r) => r.crash?.type));
  expect(types).toEqual(new Set(['Message']));
});

test('J: an error without a stack still gets a stack trace line', async ({ page, request }) => {
  await page.getByTestId('rp-weak-no-stack').click();

  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const report = (await reports(request)).reports[0]!;
  expect(report.crash?.stack_trace.length).toBeGreaterThan(0);
});

test('K: a cross-origin script error is auto-reported', async ({
  page,
  request,
}) => {
  await page.getByTestId('rp-reinit-auto-errors').click();
  await page.getByTestId('rp-cross-origin').click();

  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const report = (await reports(request)).reports[0]!;
  expect(report.trigger).toBe('non_fatal');
  expect(report.crash).toBeDefined();
});

test('L: tiny limits rate-limit automatic/captured sends', async ({ page, request }) => {
  await page.getByTestId('rp-reinit-small-limits').click();
  await page.getByTestId('rp-different-messages').click();

  await expect.poll(async () => (await reports(request)).count).toBe(2);
  await page.waitForTimeout(300);
  const summary = await stats(request);
  expect(summary.storedCount).toBe(2);
  expect(summary.byTrigger['non_fatal']).toBe(2);
});

test('M: beforeSend dropping automatic reports keeps manual ones', async ({
  page,
  request,
}) => {
  await page.getByTestId('rp-reinit-beforesend-drop').click();
  await page.getByTestId('rp-uncaught').click();
  await page.waitForTimeout(500);
  expect((await reports(request)).count).toBe(0);

  // The manual "send test report" button bypasses the automatic path.
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText('send test report: ok');
  expect((await reports(request)).count).toBe(1);
});

test('N: a throwing beforeSend still sends the report unmodified', async ({
  page,
  request,
}) => {
  await page.getByTestId('rp-reinit-beforesend-throw').click();
  await page.getByTestId('rp-uncaught').click();

  await expect.poll(async () => (await reports(request)).count).toBe(1);
  const report = (await reports(request)).reports[0]!;
  expect(report.trigger).toBe('non_fatal');
  expect(report.crash?.reason).toContain('automatic uncaught error');
});

test('O: receiver stats group stored reports by trigger', async ({
  page,
  request,
}) => {
  await page.getByTestId('send-report').click();
  await expect(page.getByTestId('event-log')).toContainText('send test report: ok');
  await page.getByTestId('rp-capture-exception').click();
  await page.getByTestId('rp-capture-message').click();

  await expect.poll(async () => (await reports(request)).count).toBe(3);
  const summary = await stats(request);
  expect(summary.byTrigger['manual']).toBe(1);
  expect(summary.byTrigger['non_fatal']).toBe(2);
});
