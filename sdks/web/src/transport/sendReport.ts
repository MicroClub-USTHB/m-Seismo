/**
 * HTTP transport for the m-Seismo ingestion API (`spec/ingestion.md`).
 *
 * - `POST` to the configured endpoint, `multipart/form-data` with a `report`
 *   part and an optional `screenshot` part.
 * - The app's SDK key (`msk_…`) goes in `Authorization: Bearer`.
 * - The backend answers `202 {"id", "status"}`.
 * - `429`, `503` and network errors are retried with backoff and jitter,
 *   honouring `Retry-After`. A timeout is not retried at once: the user
 *   already waited for it. Every attempt sends the same bytes and the same
 *   report ID, so the backend stores the report once. Other `4xx` are never
 *   retried.
 * - A report that still can't be sent is kept in the outbox and sent again
 *   when the browser is back online or the page loads again.
 *
 * Guarantees:
 * - NEVER throws — always resolves to a {@link SendResult}.
 * - Does not log the payload.
 */
import type { SdkConfig } from '../core/config';
import { createReportId } from '../core/reportBuilder';
import type { SanitizedReport } from '../privacy/sanitize';
import { getOriginalFetch } from '../network/originalFetch';
import { getInstallationId, getSessionId } from './identity';
import { enqueue, forget, readOutbox, writeOutbox } from './outbox';
import type { SendFailure, SendResult } from './types';
import { toFormData, toWireRequest } from './wire';
import type { WireRequest } from './wire';

/** Waits before each retry; the last attempt is the one after the last wait. */
export const RETRY_DELAYS_MS: readonly number[] = [500, 2_000];
const MAX_RETRY_AFTER_MS = 30_000;

export interface SendOptions {
  /** Waits before retries. Tests replace it. */
  readonly sleep?: (ms: number) => Promise<void>;
  /** Waits between attempts; defaults to {@link RETRY_DELAYS_MS}. */
  readonly retryDelaysMs?: readonly number[];
  /** Keep the report in the outbox when it can't be sent. Default true. */
  readonly keepOnFailure?: boolean;
}

/** Extracts a string `id` from an unknown parsed JSON body, if present. */
function extractId(data: unknown): string | undefined {
  if (typeof data !== 'object' || data === null) return undefined;
  const id = (data as { id?: unknown }).id;
  return typeof id === 'string' && id.length > 0 ? id : undefined;
}

function errorMessage(error: unknown): string {
  if (error instanceof Error && error.message) return error.message;
  return String(error);
}

function defaultSleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function locale(): string | undefined {
  try {
    return typeof navigator === 'undefined' ? undefined : navigator.language;
  } catch {
    return undefined;
  }
}

/** Seconds or an HTTP date, as `Retry-After` allows. */
function retryAfterMs(response: Response): number | undefined {
  const value = response.headers.get('Retry-After');
  if (value === null) return undefined;
  const seconds = Number(value);
  const ms = Number.isFinite(seconds) ? seconds * 1000 : Date.parse(value) - Date.now();
  return Number.isFinite(ms) && ms >= 0 ? Math.min(ms, MAX_RETRY_AFTER_MS) : undefined;
}

function isRetryable(failure: SendFailure): boolean {
  if (failure.kind === 'network' || failure.kind === 'timeout') return true;
  return failure.kind === 'http' && (failure.status === 429 || failure.status === 503);
}

interface Attempt {
  readonly result: SendResult;
  readonly retryAfterMs?: number;
}

async function attempt(request: WireRequest, config: SdkConfig): Promise<Attempt> {
  const fetchImpl = getOriginalFetch();
  if (typeof fetchImpl !== 'function') {
    return { result: { ok: false, kind: 'network', message: 'fetch is not available in this environment' } };
  }

  const headers: Record<string, string> = {};
  if (config.projectKey !== undefined) headers.Authorization = `Bearer ${config.projectKey}`;

  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), config.timeoutMs);
  let response: Response;
  try {
    // The captured original fetch: the SDK's own upload is never observed by
    // its own fetch instrumentation.
    response = await fetchImpl.call(globalThis, config.endpoint, {
      method: 'POST',
      headers,
      body: toFormData(request),
      signal: controller.signal,
      mode: 'cors',
    });
  } catch (error) {
    if (controller.signal.aborted) {
      return { result: { ok: false, kind: 'timeout', message: `Request timed out after ${config.timeoutMs}ms` } };
    }
    return { result: { ok: false, kind: 'network', message: errorMessage(error) } };
  } finally {
    clearTimeout(timer);
  }

  if (!response.ok) {
    const wait = retryAfterMs(response);
    return {
      result: {
        ok: false,
        kind: 'http',
        status: response.status,
        message: `HTTP ${response.status} from ${config.endpoint}`,
      },
      ...(wait !== undefined ? { retryAfterMs: wait } : {}),
    };
  }

  // The report is accepted whatever the body says.
  let id: string | undefined;
  try {
    id = extractId(await response.json());
  } catch {
    id = undefined;
  }
  return { result: id === undefined ? { ok: true, status: response.status } : { ok: true, status: response.status, id } };
}

/** Sends one prepared request, retrying what the ingestion API says to retry. */
export async function sendWireRequest(
  request: WireRequest,
  config: SdkConfig,
  options: SendOptions = {},
): Promise<SendResult> {
  const sleep = options.sleep ?? defaultSleep;
  const delays = options.retryDelaysMs ?? RETRY_DELAYS_MS;
  for (let tries = 0; ; tries += 1) {
    const { result, retryAfterMs: wait } = await attempt(request, config);
    if (result.ok) {
      // A copy kept from an earlier failed send is no longer needed.
      if (options.keepOnFailure ?? true) forget(request);
      return result;
    }
    if (!isRetryable(result)) return result;
    // A timeout already made the user wait: keep the report for later
    // instead of making them wait again.
    if (tries >= delays.length || result.kind === 'timeout') {
      if (options.keepOnFailure ?? true) enqueue(request);
      return result;
    }
    const base = delays[tries] ?? 0;
    await sleep(wait ?? base + Math.random() * base * 0.25);
  }
}

/**
 * POST a sanitized report. Never rejects.
 *
 * @param report output of `sanitize` — the transport accepts nothing else.
 * @param config validated SDK config (endpoint, timeout, SDK key).
 */
export async function sendReport(
  report: SanitizedReport,
  config: SdkConfig,
  options: SendOptions = {},
): Promise<SendResult> {
  let request: WireRequest;
  try {
    const lang = locale();
    request = toWireRequest(report, {
      installationId: getInstallationId(),
      sessionId: getSessionId(),
      ...(config.environment !== undefined ? { environment: config.environment } : {}),
      ...(config.appVersion !== undefined ? { appVersion: config.appVersion } : {}),
      ...(lang !== undefined ? { locale: lang } : {}),
      newId: createReportId,
    });
  } catch (error) {
    return { ok: false, kind: 'invalid-response', message: `The report could not be prepared: ${errorMessage(error)}` };
  }
  return sendWireRequest(request, config, options);
}

let flushing = false;

/**
 * Sends the reports kept in the outbox, oldest first. A report the backend
 * refuses for good is dropped; one that still can't be sent stays.
 */
export async function flushOutbox(config: SdkConfig, options: SendOptions = {}): Promise<void> {
  if (flushing) return;
  flushing = true;
  try {
    const pending = readOutbox();
    if (pending.length === 0) return;
    const kept: WireRequest[] = [];
    for (const [index, request] of pending.entries()) {
      const result = await sendWireRequest(request, config, { ...options, retryDelaysMs: [], keepOnFailure: false });
      if (!result.ok && isRetryable(result)) {
        // Still offline or down: keep this one and the rest for later.
        kept.push(...pending.slice(index));
        break;
      }
    }
    // Reports queued while flushing are kept too.
    const added = readOutbox().filter((item) => !pending.some((p) => p.reportJson === item.reportJson));
    writeOutbox([...kept, ...added]);
  } finally {
    flushing = false;
  }
}
