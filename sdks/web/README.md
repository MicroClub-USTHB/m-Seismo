# m-Seismo Web SDK

A browser SDK for collecting bug reports: built-in form, optional screenshots, automatic capture of uncaught errors and unhandled rejections, breadcrumbs (navigation, selected clicks), failed `fetch` diagnostics, browser/app context, and sending a unified JSON report to a backend.

## What it does

- **Built-in bug report form**: opens via keyboard shortcut (`Ctrl+Enter` by default), floating launcher, or `openReportForm()`.
- **Optional screenshot**: attach an image from the form.
- **Automatic error capture**: uncaught errors and unhandled promise rejections (configurable).
- **Breadcrumbs**: navigation and allow-listed interaction clicks.
- **Failed `fetch` diagnostics**: records failed/opaque `fetch` calls; successful calls not recorded. XHR not captured.
- **Browser/app context**: URL (sanitized), browser/platform/viewport when available, app version/environment.
- **Sent to the m-Seismo backend**: each report follows the shared [report schema](../../spec/report.schema.json) and is sent to `POST /api/v1/reports` as described in the [ingestion API](../../spec/ingestion.md): `multipart/form-data`, the app's SDK key as `Authorization: Bearer`, the screenshot as its own part.
- **Reliable delivery**: `429`, `503` and network errors are retried (honouring `Retry-After`); a report that still can't be sent is kept in `localStorage` and sent again when the browser is back online or the page loads again. The same report ID is kept, so the backend stores it once.
- **Privacy**: tokens, JWTs, `key=value` secrets, emails, phone and card numbers are redacted, in the description too.

## Quick start

```js
import { init, openReportForm, captureException, captureMessage } from '@m-seismo/web';

const ok = init({
  endpoint: 'https://seismo.example.com/api/v1/reports',
  projectKey: 'msk_…', // the app's SDK key, from the dashboard
  appVersion: '1.0.0',
  environment: 'production',
  shortcut: 'Ctrl+Enter',
  launcher: true,
  screenshot: true,
});

openReportForm();
captureException(err);
captureMessage('note');
```

`endpoint` is required (absolute http(s)). Without `projectKey` the backend answers `401`. Invalid config logs a warning and leaves the SDK disabled. `destroy()` tears down DOM side effects.

The m-Seismo backend accepts reports from any origin (CORS), so the SDK works on any site.

## Run it locally

**Prerequisites:** Node.js v20.20.0.

From `sdks/web/`:
```bash
npm ci
```

In separate terminals:
```bash
node tools/mock-receiver/server.mjs  # http://localhost:4010, answers like the ingestion API
npm run dev                          # http://localhost:5173
```

**4-step walkthrough:** (1) Check receiver up. (2) Trigger a scenario. (3) Open form (launcher or Ctrl+Enter) and send. (4) Read the report in the test app "Output" or at `http://localhost:4010/__viewer`.

## Test it

From `sdks/web/`:

| Task | Command |
| --- | --- |
| Typecheck | `npm run typecheck` |
| Unit tests | `npm test` |
| Build | `npm run build` |
| E2E (one project) | `npx playwright test --project=chromium` |
| E2E (chromium+firefox) | `npm run test:e2e:local` |
| E2E (all) | `npm run test:e2e` |
| Against the real backend (Docker) | `make web-e2e-backend`, from the repository root |

Open Playwright report with `npx playwright show-report`.  
The e2e suites use the mock receiver, which can play outages (`503`, `429`, timeouts) on demand. `tests/backend` runs the SDK against the real backend started with Docker, to check that both agree on the format, the key and CORS.

**CI:** `.github/workflows/web-ci.yml` runs typecheck, unit tests and build on Node 20, then the tests against the real backend.

## Main components

| Folder | Responsibility |
| --- | --- |
| `src/core` | Config/validation, lifecycle/init/destroy, types/version/events |
| `src/form`, `src/theme` | Shadow-DOM form, launcher, theme |
| `src/errors` | Error normalization |
| `src/context` | Context collection and URL/query sanitization |
| `src/network` | Fetch instrumentation |
| `src/privacy` | Sanitization boundary |
| `src/transport` | HTTP send |
| `src/diagnostics`, `src/collectors` | Diagnostics buffer and collectors |
| `src/reporting` | Processor, fingerprinting, dedup/limits, runtime |
| `tools/mock-receiver` | Local mock ingest (dev/e2e) |
| `test-app` | Test app/lab |
| `tests` | Unit and e2e tests |

**Flow:** `form / collectors -> context + diagnostics -> report processor -> sanitize -> transport -> backend`

## Report format

What reaches the backend is the shared [report schema](../../spec/report.schema.json) (snake_case, `trigger` `manual` for the form and `non_fatal` for errors), built by `src/transport/wire.ts`. What the schema has no field for is sent as log lines (see the limitations below).

The mock receiver validates every report against `spec/report.schema.json`.

## Configuration

| Option | Type | Default | Notes |
| --- | --- | --- | --- |
| `endpoint` | `string` (http(s)) | — | Required. |
| `appVersion`/`environment` | `string` | — | Sent as `release` and `environment` (`unknown` and `production` when unset). |
| `projectKey` | `string` | — | The app's SDK key (`msk_…`), sent as `Authorization: Bearer`. |
| `timeoutMs` | `number` | `10000` | Request timeout. A timed-out report is kept and sent again later. |
| `shortcut` | `string \| false` | `'Ctrl+Enter'` | Invalid disables with warning. |
| `launcher` | `boolean \| {label?,position?}` | `false` | Floating button. |
| `screenshot` | `boolean` | `true` | Offer screenshot in form. |
| `privacy.sensitiveQueryParams` | `string[]` | — | Extra params to redact. |
| `diagnostics` | `object` | see code | Errors/rej/nav/interactions/network true by default; element text false; include true; maxEvents 50; maxAgeMs 600000. |
| `reporting` | `object` | see code | `autoReport` 'off' by default; `sendCapturedExceptions` true; limits as configured. |
| `onEvent` | `function` | — | Event listener. |

## Limitations / roadmap

- **Privacy:** pattern-based redaction; a secret written in plain prose ("my password is …") is not caught.
- **Screenshots:** only a picked PNG or JPEG file; no automatic capture of the page.
- **Report shape:** what the schema has no field for (the error's context, flags, occurrence count) is sent as log lines.
- **Capture gaps:** no XHR, no `console.error`; CSS/layout problems not auto-detected.
- **Other:** no source-map resolution; weak fingerprints possible for cross-origin script errors.

## Project status

- **Package:** `@m-seismo/web` v0.0.0 (private, **not published yet**)
- **Location:** `sdks/web/`
