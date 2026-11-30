import { afterEach, describe, expect, it, vi } from 'vitest';
import { buildReport, sanitize, sendReport } from '@m-seismo/web';
import type { SdkConfig } from '@m-seismo/web';
import { resetOriginalFetch } from '@sdk/network/originalFetch';
import { toWireReport, toWireRequest } from '@sdk/transport/wire';
import type { BuildReportInput } from '@sdk/core/reportBuilder';

const ISO = '2026-10-19T12:00:00.000Z';
const IDENTITY = {
  installationId: '5b8f2c1e-9a4d-4e7b-8c3f-1d2e6a9b0c47',
  sessionId: 's-1',
  newId: () => '0192a5f0-7c3e-7d4a-9b1e-3f6a2c8d4e51',
};

function report(input: Partial<BuildReportInput> = {}) {
  return sanitize(
    buildReport(
      {
        type: 'manual',
        trigger: 'form',
        description: 'x',
        context: { timestamp: ISO, application: {} },
        ...input,
      },
      { reportId: 'not-a-uuid' },
    ),
  );
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  resetOriginalFetch();
});

describe('toWireReport', () => {
  it('fills required fields when the context has nothing', () => {
    const wire = toWireReport(report({ description: '   ' }), IDENTITY);
    expect(wire).toMatchObject({
      environment: 'production',
      release: { version: 'unknown', build: 'unknown' },
      device: { os_name: 'unknown', os_version: 'unknown', model: 'browser' },
    });
    expect(wire.user_input).toBeUndefined();
    expect(wire.breadcrumbs).toBeUndefined();
    expect(wire.logs).toBeUndefined();
  });

  it('uses the configured version and environment when the context has none', () => {
    const wire = toWireReport(report(), { ...IDENTITY, appVersion: '3.1', environment: 'qa', locale: 'fr-DZ' });
    expect(wire).toMatchObject({ environment: 'qa', release: { version: '3.1' }, device: { locale: 'fr-DZ' } });
  });

  it('describes the browser and the orientation', () => {
    const wire = toWireReport(
      report({
        context: {
          timestamp: ISO,
          application: {},
          platform: 'macOS',
          browser: { name: 'Chrome', version: '140' },
          viewport: { width: 1200, height: 800 },
        },
      }),
      IDENTITY,
    );
    expect(wire.device).toEqual({ os_name: 'macOS', os_version: 'unknown', model: 'Chrome 140', orientation: 'landscape' });
  });

  it('builds a crash from an error without a stack or a message', () => {
    const wire = toWireReport(
      report({ type: 'automatic_error', trigger: 'automatic', description: null, error: { type: '', message: '' } }),
      IDENTITY,
    );
    expect(wire.trigger).toBe('non_fatal');
    expect(wire.crash).toEqual({ type: 'Error', stack_trace: [': '] });
  });

  it('clips long values to the schema limits', () => {
    const wire = toWireReport(
      report({
        description: 'word '.repeat(4_000),
        error: { type: 'E', message: 'm'.repeat(5000), stack: `${'at f '.repeat(400)}\n` },
      }),
      IDENTITY,
    );
    expect((wire.user_input as { description: string }).description).toHaveLength(10_000);
    const crash = wire.crash as { reason: string; stack_trace: string[] };
    expect(crash.reason).toHaveLength(4000);
    expect(crash.stack_trace).toEqual(['at f '.repeat(400).trim().slice(0, 1000)]);
  });

  it('repairs timestamps and odd network values', () => {
    const wire = toWireReport(
      report({
        context: { timestamp: 'garbage', application: {} },
        networkFailures: [
          { timestamp: '2026-10-19T12:00:00Z', method: '', url: 'https://a.test', status: 0, durationMs: Number.NaN, category: 'network_error' },
        ],
        breadcrumbs: [{ timestamp: 'nope', category: 'sdk', message: 'ready' }],
      }),
      IDENTITY,
    );
    expect(wire.occurred_at).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/);
    expect(wire.network_requests).toEqual([
      { timestamp: ISO, url: 'https://a.test', method: 'GET', status_code: null, duration_ms: 0 },
    ]);
    expect(wire.breadcrumbs).toEqual([{ timestamp: wire.occurred_at, kind: 'custom', message: 'sdk: ready' }]);
  });
});

describe('error details', () => {
  it('keep the app context and the occurrence count as log lines', () => {
    const wire = toWireReport(
      report({
        type: 'captured_exception',
        trigger: 'api',
        description: null,
        error: { type: 'Error', message: 'x', timestamp: ISO, context: { feature: 'checkout' }, occurrences: 11, flags: ['weak-fingerprint'] },
      }),
      IDENTITY,
    );
    expect(wire.logs).toEqual([
      { timestamp: ISO, level: 'info', message: 'context: {"feature":"checkout"}' },
      { timestamp: ISO, level: 'info', message: 'flags: weak-fingerprint' },
      { timestamp: ISO, level: 'info', message: 'This error happened 11 times since it was last reported.' },
      { timestamp: ISO, level: 'info', message: 'Handled error, reported by the app with captureException().' },
    ]);
  });
});

describe('tap breadcrumbs', () => {
  it('say which element was tapped', () => {
    const wire = toWireReport(
      report({
        breadcrumbs: [
          {
            timestamp: ISO,
            category: 'interaction',
            message: 'click on <button>',
            data: { action: 'click', target: { tag: 'button', id: 'save', testId: 'save-btn', role: 'button', type: 'submit', name: 'go', label: 'Save' } },
          },
          { timestamp: ISO, category: 'interaction', message: 'submit on <form>', data: { action: 'submit', target: { tag: 'form' } } },
          { timestamp: ISO, category: 'interaction', message: 'click on <a>' },
        ],
      }),
      IDENTITY,
    );
    expect((wire.breadcrumbs as { message: string }[]).map((c) => c.message)).toEqual([
      'click on <button#save data-testid="save-btn" role="button" type="submit" name="go" "Save">',
      'submit on <form>',
      'click on <a>',
    ]);
  });
});

describe('toWireRequest', () => {
  it('keeps a JPEG screenshot', () => {
    const request = toWireRequest(
      report({ screenshot: { name: 's', mimeType: 'image/jpeg', sizeBytes: 1, dataBase64: 'AA==' } }),
      IDENTITY,
    );
    expect(request.screenshot).toEqual({ mimeType: 'image/jpeg', dataBase64: 'AA==' });
  });
});

describe('sendReport preparation', () => {
  const config = {
    endpoint: 'https://receiver.test/api/v1/reports',
    timeoutMs: 1000,
  } as unknown as SdkConfig;

  it('waits between retries by default', async () => {
    vi.useFakeTimers();
    const fetchMock = vi
      .fn(() => Promise.resolve(new Response('{}', { status: 202 })))
      .mockResolvedValueOnce(new Response('{}', { status: 503 }));
    vi.stubGlobal('fetch', fetchMock);
    const promise = sendReport(report(), config);
    await vi.advanceTimersByTimeAsync(2000);
    await expect(promise).resolves.toEqual({ ok: true, status: 202 });
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it('never throws when the report cannot be prepared', async () => {
    const broken = { ...report(), context: null } as unknown as Parameters<typeof sendReport>[0];
    await expect(sendReport(broken, config)).resolves.toMatchObject({ ok: false });
  });
});
