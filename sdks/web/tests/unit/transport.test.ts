// @vitest-environment happy-dom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { buildReport, flushOutbox, sanitize, sendReport } from '@m-seismo/web';
import { readOutbox } from '@sdk/transport/outbox';
import { resetIdentity } from '@sdk/transport/identity';
import { resetOriginalFetch } from '@sdk/network/originalFetch';
import type { DiagnosticsConfig, ReportingConfig, SdkConfig } from '@m-seismo/web';

function makeDiagnostics(): DiagnosticsConfig {
  return {
    maxEvents: 100,
    maxAgeMs: 600_000,
    captureUncaughtErrors: true,
    captureUnhandledRejections: true,
    captureNavigation: true,
    captureInteractions: true,
    captureNetwork: true,
    captureElementText: false,
    includeInReports: true,
  };
}

function makeReporting(): ReportingConfig {
  return {
    autoReport: 'off',
    sendCapturedExceptions: true,
    dedupWindowMs: 60_000,
    maxAutoReportsPerMinute: 5,
    maxAutoReportsPerSession: 50,
  };
}

function makeConfig(
  overrides: { endpoint?: string; projectKey?: string; timeoutMs?: number } = {},
): SdkConfig {
  const config: {
    endpoint: string;
    projectKey?: string;
    timeoutMs: number;
    shortcut: false;
    launcher: { enabled: false };
    screenshot: boolean;
    diagnostics: DiagnosticsConfig;
    reporting: ReportingConfig;
  } = {
    endpoint: overrides.endpoint ?? 'https://receiver.test/api/reports',
    timeoutMs: overrides.timeoutMs ?? 10_000,
    shortcut: false,
    launcher: { enabled: false },
    screenshot: true,
    diagnostics: makeDiagnostics(),
    reporting: makeReporting(),
  };
  if (overrides.projectKey !== undefined) config.projectKey = overrides.projectKey;
  return config;
}

const REPORT_ID = '0192a5f0-7c3e-7d4a-9b1e-3f6a2c8d4e51';

function makeReport(screenshot: { mimeType: string } | null = null) {
  return sanitize(
    buildReport(
      {
        type: 'manual',
        trigger: 'form',
        description: 'transport test',
        context: {
          url: 'https://app.test/',
          timestamp: new Date('2026-01-02T03:04:05.000Z').toISOString(),
          application: { version: '2.4.0', environment: 'staging' },
        },
        screenshot:
          screenshot === null
            ? null
            : { name: 's', mimeType: screenshot.mimeType, sizeBytes: 3, dataBase64: btoa('abc') },
      },
      { reportId: REPORT_ID },
    ),
  );
}

function jsonResponse(status: number, body: unknown, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json', ...headers },
  });
}

async function reportPart(init: RequestInit): Promise<Record<string, unknown>> {
  const part = (init.body as FormData).get('report') as Blob;
  expect(part.type).toBe('application/json');
  return JSON.parse(await part.text()) as Record<string, unknown>;
}

const sleeps: number[] = [];
const NO_WAIT = {
  sleep: async (ms: number) => {
    sleeps.push(ms);
  },
};

// Node 26 has its own, empty localStorage global that hides the DOM one.
function memoryStorage(): Storage {
  const items = new Map<string, string>();
  return {
    get length() {
      return items.size;
    },
    clear: () => items.clear(),
    getItem: (key) => items.get(key) ?? null,
    key: (index) => [...items.keys()][index] ?? null,
    removeItem: (key) => void items.delete(key),
    setItem: (key, value) => void items.set(key, String(value)),
  };
}

beforeEach(() => {
  sleeps.length = 0;
  vi.stubGlobal('localStorage', memoryStorage());
  resetIdentity();
  resetOriginalFetch();
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  resetOriginalFetch();
});

describe('sendReport request', () => {
  it('POSTs multipart with the report part and the SDK key as a Bearer token', async () => {
    const fetchMock = vi.fn((_url: string, _init: RequestInit) =>
      Promise.resolve(jsonResponse(202, { id: REPORT_ID, status: 'accepted' })),
    );
    vi.stubGlobal('fetch', fetchMock);

    const result = await sendReport(makeReport(), makeConfig({ projectKey: 'msk_test' }));

    expect(result).toEqual({ ok: true, status: 202, id: REPORT_ID });
    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe('https://receiver.test/api/reports');
    expect(init.method).toBe('POST');
    const headers = init.headers as Record<string, string>;
    expect(headers.Authorization).toBe('Bearer msk_test');
    // The browser sets the multipart boundary itself.
    expect(headers['Content-Type']).toBeUndefined();
    expect(init.body).toBeInstanceOf(FormData);
  });

  it('sends no Authorization header without an SDK key', async () => {
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})));
    vi.stubGlobal('fetch', fetchMock);
    await sendReport(makeReport(), makeConfig());
    expect((fetchMock.mock.calls[0]![1].headers as Record<string, string>).Authorization).toBeUndefined();
  });

  it('maps the report to the ingestion schema', async () => {
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})));
    vi.stubGlobal('fetch', fetchMock);
    await sendReport(makeReport(), makeConfig());
    const report = await reportPart(fetchMock.mock.calls[0]![1]);

    expect(report).toMatchObject({
      schema_version: 1,
      id: REPORT_ID,
      platform: 'web',
      sdk: { name: 'm-seismo-web' },
      environment: 'staging',
      release: { version: '2.4.0', build: '2.4.0' },
      occurred_at: '2026-01-02T03:04:05.000Z',
      trigger: 'manual',
      auto_submitted: false,
      consent: 'given',
      user_input: { description: 'transport test' },
    });
    expect(report.installation_id).toMatch(/^[0-9a-f-]{36}$/);
    expect(report.session_id).toEqual(expect.any(String));
  });

  it('keeps the installation ID across reports', async () => {
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})));
    vi.stubGlobal('fetch', fetchMock);
    await sendReport(makeReport(), makeConfig());
    resetIdentity();
    await sendReport(makeReport(), makeConfig());
    const first = await reportPart(fetchMock.mock.calls[0]![1]);
    const second = await reportPart(fetchMock.mock.calls[1]![1]);
    expect(second.installation_id).toBe(first.installation_id);
    expect(second.session_id).not.toBe(first.session_id);
  });

  it('sends a PNG or JPEG screenshot as its own part', async () => {
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})));
    vi.stubGlobal('fetch', fetchMock);
    await sendReport(makeReport({ mimeType: 'image/png' }), makeConfig());
    const shot = (fetchMock.mock.calls[0]![1].body as FormData).get('screenshot') as Blob;
    expect(shot.type).toBe('image/png');
    expect(await shot.text()).toBe('abc');
  });

  it('leaves out a screenshot of another type', async () => {
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})));
    vi.stubGlobal('fetch', fetchMock);
    await sendReport(makeReport({ mimeType: 'image/gif' }), makeConfig());
    expect((fetchMock.mock.calls[0]![1].body as FormData).get('screenshot')).toBeNull();
  });
});

describe('sendReport retries', () => {
  it.each([429, 503])('retries HTTP %i with the same report, then succeeds', async (status) => {
    const fetchMock = vi
      .fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})))
      .mockResolvedValueOnce(jsonResponse(status, { code: 'x' }));
    vi.stubGlobal('fetch', fetchMock);

    const result = await sendReport(makeReport(), makeConfig(), NO_WAIT);

    expect(result).toEqual({ ok: true, status: 202 });
    expect(fetchMock).toHaveBeenCalledTimes(2);
    const first = await reportPart(fetchMock.mock.calls[0]![1]);
    const second = await reportPart(fetchMock.mock.calls[1]![1]);
    expect(second).toEqual(first);
  });

  it('honours Retry-After', async () => {
    const fetchMock = vi
      .fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})))
      .mockResolvedValueOnce(jsonResponse(429, { code: 'rate_limited' }, { 'Retry-After': '7' }));
    vi.stubGlobal('fetch', fetchMock);
    await sendReport(makeReport(), makeConfig(), NO_WAIT);
    expect(sleeps).toEqual([7000]);
  });

  it.each([400, 401, 413, 415])('never retries HTTP %i', async (status) => {
    const fetchMock = vi.fn(() => Promise.resolve(jsonResponse(status, { code: 'x' })));
    vi.stubGlobal('fetch', fetchMock);
    const result = await sendReport(makeReport(), makeConfig(), NO_WAIT);
    expect(result).toMatchObject({ ok: false, kind: 'http', status });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(readOutbox()).toEqual([]);
  });

  it('gives up on a network failure after the retries and keeps the report', async () => {
    const fetchMock = vi.fn(() => Promise.reject(new TypeError('Failed to fetch')));
    vi.stubGlobal('fetch', fetchMock);

    const result = await sendReport(makeReport(), makeConfig(), NO_WAIT);

    expect(result).toMatchObject({ ok: false, kind: 'network' });
    if (!result.ok) expect(result.message).toContain('Failed to fetch');
    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(readOutbox()).toHaveLength(1);
  });

  it('times out a request that never answers', async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn(
      (_url: string, init: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          init.signal?.addEventListener('abort', () => reject(new Error('aborted')));
        }),
    );
    vi.stubGlobal('fetch', fetchMock);

    const promise = sendReport(makeReport(), makeConfig({ timeoutMs: 1000 }), {
      ...NO_WAIT,
      retryDelaysMs: [],
      keepOnFailure: false,
    });
    await vi.advanceTimersByTimeAsync(1000);
    const result = await promise;

    expect(result).toMatchObject({ ok: false, kind: 'timeout' });
    if (!result.ok) expect(result.message).toContain('1000ms');
  });

  it('keeps a timed-out report for later without retrying at once', async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn(
      (_url: string, init: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          init.signal?.addEventListener('abort', () => reject(new Error('aborted')));
        }),
    );
    vi.stubGlobal('fetch', fetchMock);
    const promise = sendReport(makeReport(), makeConfig({ timeoutMs: 1000 }), NO_WAIT);
    await vi.advanceTimersByTimeAsync(1000);
    await expect(promise).resolves.toMatchObject({ ok: false, kind: 'timeout' });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(readOutbox()).toHaveLength(1);
  });
});

describe('flushOutbox', () => {
  it('sends the kept reports with the same bytes and empties the outbox', async () => {
    vi.stubGlobal('fetch', vi.fn(() => Promise.reject(new TypeError('offline'))));
    await sendReport(makeReport(), makeConfig(), NO_WAIT);
    const kept = readOutbox();
    expect(kept).toHaveLength(1);

    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(jsonResponse(202, {})));
    vi.stubGlobal('fetch', fetchMock);
    resetOriginalFetch();
    await flushOutbox(makeConfig());

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(JSON.stringify(await reportPart(fetchMock.mock.calls[0]![1]))).toBe(kept[0]!.reportJson);
    expect(readOutbox()).toEqual([]);
  });

  it('a later successful send of the same report clears its kept copy', async () => {
    vi.stubGlobal('fetch', vi.fn(() => Promise.reject(new TypeError('offline'))));
    await sendReport(makeReport(), makeConfig(), NO_WAIT);
    expect(readOutbox()).toHaveLength(1);
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve(jsonResponse(202, {}))));
    resetOriginalFetch();
    await sendReport(makeReport(), makeConfig(), NO_WAIT);
    expect(readOutbox()).toEqual([]);
  });

  it('keeps the reports while the backend is still unreachable', async () => {
    vi.stubGlobal('fetch', vi.fn(() => Promise.reject(new TypeError('offline'))));
    await sendReport(makeReport(), makeConfig(), NO_WAIT);
    await flushOutbox(makeConfig());
    expect(readOutbox()).toHaveLength(1);
  });

  it('drops a report the backend refuses for good', async () => {
    vi.stubGlobal('fetch', vi.fn(() => Promise.reject(new TypeError('offline'))));
    await sendReport(makeReport(), makeConfig(), NO_WAIT);
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve(jsonResponse(400, { code: 'invalid_report' }))));
    resetOriginalFetch();
    await flushOutbox(makeConfig());
    expect(readOutbox()).toEqual([]);
  });
});
