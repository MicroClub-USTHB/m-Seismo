/**
 * Acceptance B — an exception happened shortly before the user opened the form.
 * The manual report must carry that error (as its `crash` details) without
 * the user having to reproduce it.
 */
import { expect, test } from '@playwright/test';
import {
  description,
  getReports,
  openForm,
  resetReceiver,
  submitDescription,
  waitForFormClosed,
  waitForSuccess,
} from './helpers';

test.beforeEach(async ({ page, request }) => {
  await resetReceiver(request);
  await page.goto('/');
});

test('B: a recent uncaught exception is attached to the manual report', async ({
  page,
  request,
}) => {
  const pageError = page.waitForEvent('pageerror');
  await page.getByTestId('diag-uncaught-typeerror').click();
  const error = await pageError;
  expect(error.name).toBe('TypeError');

  await openForm(page);
  await page.getByTestId('mseismo-description').fill('I saw this error just before reporting');
  await page.getByTestId('mseismo-send').click();

  await waitForSuccess(page);
  await waitForFormClosed(page);

  const reports = await getReports(request);
  expect(reports).toHaveLength(1);
  const report = reports[0]!;

  expect(report.trigger).toBe('manual');
  expect(report.consent).toBe('given');
  expect(description(report)).toBe('I saw this error just before reporting');

  expect(report.crash?.type).toBe('TypeError');
  expect(report.crash?.reason).toContain('diagnostics TypeError');
  expect(report.crash?.stack_trace.length).toBeGreaterThan(0);

  expect(report.breadcrumbs?.some((crumb) => crumb.message.startsWith('error: '))).toBe(true);
  expect(report.logs?.some((line) => line.level === 'error')).toBe(true);
});

test('B: an exception after opening the form is still attached', async ({ page, request }) => {
  await openForm(page);

  const pageError = page.waitForEvent('pageerror');
  await page.evaluate(() => {
    setTimeout(() => {
      throw new Error('thrown while the form was open');
    }, 0);
  });
  await pageError;

  await submitDescription(page, 'and then it threw while typing');
  await waitForSuccess(page);
  await waitForFormClosed(page);

  const reports = await getReports(request);
  expect(reports[0]!.trigger).toBe('manual');
  expect(reports[0]!.crash?.reason).toContain('thrown while the form was open');
});

test('B: with no recent error the report stays a plain manual report', async ({
  page,
  request,
}) => {
  await openForm(page);
  await submitDescription(page, 'nothing crashed, this is a feature request');
  await waitForSuccess(page);
  await waitForFormClosed(page);

  const reports = await getReports(request);
  expect(reports[0]!.trigger).toBe('manual');
  expect(reports[0]!.crash).toBeUndefined();
});
