import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import Ajv2020 from 'ajv/dist/2020';
import { beforeAll, describe, expect, it } from 'vitest';
import { processReport } from '@sdk/reporting/processor';
import type { ProcessReportInput, ReportProcessorDeps } from '@sdk/reporting/processor';
import { ReportLimiter } from '@sdk/reporting/limiter';
import type { BeforeSendHook, ReportingConfig, SdkConfig } from '@sdk/core/config';
import type { DiagnosticsSelection } from '@sdk/diagnostics/select';
import type { ErrorDiagnosticEvent } from '@sdk/diagnostics/types';
import type { ReportContext } from '@sdk/core/types';
import type { SanitizedReport } from '@sdk/privacy/sanitize';
import type { SendResult } from '@sdk/transport/types';
import { toWireReport } from '@sdk/transport/wire';

const ISO = '2026-10-19T12:00:00.000Z';
const NOW = Date.parse(ISO);

// The schema every SDK follows, shared with the backend.
const SCHEMA_PATH = fileURLToPath(new URL('../../../../../spec/report.schema.json', import.meta.url));
let validate: (report: unknown) => boolean;

beforeAll(() => {
  const schema = JSON.parse(readFileSync(SCHEMA_PATH, 'utf8'));
  validate = new Ajv2020({ allErrors: true, strict: false }).compile(schema);
});

function makeConfig(opts: { beforeSend?: BeforeSendHook } = {}): SdkConfig {
  const reporting: ReportingConfig = {
    autoReport: 'off',
    sendCapturedExceptions: true,
    dedupWindowMs: 60_000,
    maxAutoReportsPerMinute: 5,
    maxAutoReportsPerSession: 50,
    ...(opts.beforeSend !== undefined ? { beforeSend: opts.beforeSend } : {}),
  };
  return {
    endpoint: 'https://receiver.test/api/reports',
    timeoutMs: 10_000,
    shortcut: false,
    launcher: { enabled: false },
    screenshot: true,
    diagnostics: {
      maxEvents: 100,
      maxAgeMs: 600_000,
      captureUncaughtErrors: true,
      captureUnhandledRejections: true,
      captureNavigation: true,
      captureInteractions: true,
      captureNetwork: true,
      captureElementText: false,
      includeInReports: true,
    },
    reporting,
  };
}

const CONTEXT: ReportContext = { url: 'https://app.test/checkout', timestamp: ISO, application: {} };

const EMPTY: DiagnosticsSelection = { breadcrumbs: [], networkFailures: [], error: null };

function makeEvent(): ErrorDiagnosticEvent {
  return {
    kind: 'error',
    id: 'e-1',
    timestamp: ISO,
    handled: false,
    error: { type: 'TypeError', message: 'boom', stack: 'TypeError: boom\n    at save (/app/a.js:1:1)' },
  };
}

function makeDeps(selection: DiagnosticsSelection = EMPTY) {
  const sent: SanitizedReport[] = [];
  const deps: ReportProcessorDeps = {
    now: () => NOW,
    createId: () => 'r-1',
    getConfig: () => makeConfig(),
    collectContext: () => CONTEXT,
    selectDiagnostics: () => selection,
    send: async (report): Promise<SendResult> => {
      sent.push(report);
      return { ok: true, status: 201, id: 'srv-1' };
    },
    limiter: new ReportLimiter({ dedupWindowMs: 60_000, maxPerMinute: 5, maxPerSession: 50 }),
    warn: () => undefined,
  };
  return { deps, sent };
}

const ERROR_SELECTION: DiagnosticsSelection = {
  breadcrumbs: [],
  networkFailures: [],
  error: { type: 'Error', message: 'recent', stack: 'Error: recent\n    at f (/app/f.js:1:1)', handled: false, timestamp: ISO },
};

const IDENTITY = {
  installationId: '5b8f2c1e-9a4d-4e7b-8c3f-1d2e6a9b0c47',
  sessionId: 'c41d9e2a-6b7f-4a3c-9e8d-2f1a5b6c7d80',
  locale: 'fr-DZ',
  newId: () => '0192a5f0-7c3e-7d4a-9b1e-3f6a2c8d4e51',
};

/** What the transport sends as the `report` part for this input. */
async function produce(input: ProcessReportInput, selection?: DiagnosticsSelection): Promise<Record<string, unknown>> {
  const { deps, sent } = makeDeps(selection);
  await processReport(input, deps);
  expect(sent).toHaveLength(1);
  return toWireReport(sent[0]!, IDENTITY);
}

function check(report: unknown): void {
  const ok = validate(report);
  expect((validate as unknown as { errors?: unknown }).errors ?? null).toBeNull();
  expect(ok).toBe(true);
}

describe('spec/report.schema.json contract', () => {
  it('accepts a form report', async () => {
    check(await produce({ source: 'form', description: 'broken' }));
  });

  it('accepts a form report with a recent error', async () => {
    const report = await produce({ source: 'form', description: 'broken' }, ERROR_SELECTION);
    check(report);
    expect(report.trigger).toBe('manual');
    expect(report.crash).toBeDefined();
  });

  it('accepts an automatic error as a non-fatal crash', async () => {
    const report = await produce({ source: 'automatic', event: makeEvent() });
    check(report);
    expect(report.trigger).toBe('non_fatal');
  });

  it('accepts a captured exception', async () => {
    check(await produce({ source: 'api', event: { ...makeEvent(), handled: true } }));
  });

  it('accepts a captured message', async () => {
    check(await produce({ source: 'api', message: 'checkout stalled' }));
  });

  it('accepts breadcrumbs, network failures and a non-UUID report ID', async () => {
    const report = await produce(
      { source: 'form', description: 'broken' },
      {
        error: null,
        breadcrumbs: [
          { timestamp: ISO, category: 'navigation', message: '/checkout' },
          { timestamp: ISO, category: 'interaction', message: 'click button#pay' },
          { timestamp: ISO, category: 'error', message: 'TypeError: boom', level: 'error' },
        ],
        networkFailures: [
          { timestamp: ISO, method: 'POST', url: 'https://api.test/pay', status: 502, durationMs: 12.6, category: 'http_error' },
          { timestamp: ISO, method: 'GET', url: 'https://api.test/x', durationMs: 3, category: 'network_error' },
        ],
      },
    );
    check(report);
    expect(report.id).toBe(IDENTITY.newId());
    expect(report.network_requests).toEqual([
      { timestamp: ISO, url: 'https://api.test/pay', method: 'POST', status_code: 502, duration_ms: 13 },
      { timestamp: ISO, url: 'https://api.test/x', method: 'GET', status_code: null, duration_ms: 3 },
    ]);
  });

  it('rejects a crash trigger without crash details', () => {
    expect(validate({ ...EXAMPLE, trigger: 'non_fatal' })).toBe(false);
  });
});

const EXAMPLE = {
  schema_version: 1,
  id: '0192a5f0-7c3e-7d4a-9b1e-3f6a2c8d4e51',
  installation_id: IDENTITY.installationId,
  session_id: IDENTITY.sessionId,
  occurred_at: ISO,
  platform: 'web',
  sdk: { name: 'm-seismo-web', version: '0.0.0' },
  environment: 'production',
  release: { version: '1', build: '1' },
  trigger: 'manual',
  device: { os_name: 'macOS', os_version: 'unknown', model: 'Chrome 140' },
};
