/**
 * Page for the real-backend tests (tests/backend): initializes the SDK with
 * the endpoint and key from the query string and logs the SDK's events.
 */
import { captureException, init, openReportForm } from '@m-seismo/web';

const params = new URLSearchParams(window.location.search);
const key = params.get('key');
const log = document.querySelector<HTMLPreElement>('[data-testid="event-log"]')!;

init({
  endpoint: params.get('endpoint') ?? '',
  ...(key ? { projectKey: key } : {}),
  appVersion: '1.2.3',
  environment: 'e2e',
  screenshot: true,
  onEvent: (event) => {
    const status = 'status' in event && event.status !== undefined ? ` status=${event.status}` : '';
    log.textContent += `sdk event: ${event.type}${status}\n`;
  },
});

document
  .querySelector('[data-testid="open-form"]')!
  .addEventListener('click', () => openReportForm());

Object.assign(window, { captureException });
