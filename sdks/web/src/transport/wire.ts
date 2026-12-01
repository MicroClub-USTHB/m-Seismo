/**
 * Wire format: turns the SDK's report into the request the m-Seismo backend
 * accepts (`spec/ingestion.md`): a `multipart/form-data` body with a `report`
 * part valid against `spec/report.schema.json` (version 1) and an optional
 * `screenshot` part.
 */
import type {
  ReportBreadcrumb,
  ReportError,
  ReportNetworkFailure,
  ReportPayload,
} from '../core/types';
import { SDK_VERSION } from '../core/version';

export const WIRE_SCHEMA_VERSION = 1;
export const SDK_NAME = 'm-seismo-web';

/** Screenshot types the backend accepts. */
export const WIRE_SCREENSHOT_TYPES: readonly string[] = ['image/png', 'image/jpeg'];

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const TIMESTAMP = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/;

const MAX_BREADCRUMBS = 200;
const MAX_LOGS = 500;
const MAX_REQUESTS = 100;
const MAX_FRAMES = 512;

/** Values the backend needs that the report itself doesn't carry. */
export interface WireIdentity {
  readonly installationId: string;
  readonly sessionId: string;
  readonly environment?: string;
  readonly appVersion?: string;
  readonly locale?: string;
  /** Used when the report ID is not a UUID. */
  readonly newId: () => string;
}

export interface WireScreenshot {
  readonly mimeType: string;
  readonly dataBase64: string;
}

/** One request: the JSON of the `report` part and the screenshot, if any. */
export interface WireRequest {
  readonly reportJson: string;
  readonly screenshot: WireScreenshot | null;
}

type Json = Record<string, unknown>;

function clip(value: string, max: number): string {
  return value.length > max ? value.slice(0, max) : value;
}

function nonEmpty(value: string | undefined, fallback: string, max: number): string {
  const trimmed = value?.trim();
  return clip(trimmed !== undefined && trimmed.length > 0 ? trimmed : fallback, max);
}

function timestamp(value: string | undefined, fallback: string): string {
  if (value !== undefined && TIMESTAMP.test(value)) return value;
  const parsed = value !== undefined ? Date.parse(value) : Number.NaN;
  return Number.isNaN(parsed) ? fallback : new Date(parsed).toISOString();
}

function stackFrames(error: ReportError): string[] {
  const frames = (error.stack ?? '')
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line.length > 0)
    .slice(0, MAX_FRAMES)
    .map((line) => clip(line, 1000));
  return frames.length > 0 ? frames : [clip(`${error.type}: ${error.message}`, 1000)];
}

function crash(error: ReportError): Json {
  const out: Json = {
    type: nonEmpty(error.type, 'Error', 256),
    stack_trace: stackFrames(error),
  };
  if (error.message.length > 0) out.reason = clip(error.message, 4000);
  return out;
}

const BREADCRUMB_KIND: Record<ReportBreadcrumb['category'], string> = {
  navigation: 'navigation',
  interaction: 'tap',
  error: 'custom',
  unhandledrejection: 'custom',
  captured: 'custom',
  sdk: 'custom',
};

const ERROR_CATEGORIES = new Set(['error', 'unhandledrejection', 'captured']);

/** `click on <button#save data-testid="save" "Save">`: what was tapped, for a reader. */
function tapMessage(crumb: ReportBreadcrumb): string {
  const data = crumb.data;
  const target = data?.['target'];
  if (typeof target !== 'object' || target === null || Array.isArray(target)) return crumb.message;
  const t = target as Record<string, unknown>;
  const text = (key: string): string | undefined => (typeof t[key] === 'string' ? (t[key] as string) : undefined);
  const action = typeof data?.['action'] === 'string' ? data['action'] : 'click';
  const id = text('id');
  const attrs = [
    text('testId') !== undefined ? `data-testid="${text('testId')}"` : undefined,
    text('role') !== undefined ? `role="${text('role')}"` : undefined,
    text('type') !== undefined ? `type="${text('type')}"` : undefined,
    text('name') !== undefined ? `name="${text('name')}"` : undefined,
    text('label') !== undefined ? `"${text('label')}"` : undefined,
  ].filter((part) => part !== undefined);
  const element = `${text('tag') ?? 'element'}${id !== undefined ? `#${id}` : ''}`;
  return `${action} on <${[element, ...attrs].join(' ')}>`;
}

function breadcrumbMessage(crumb: ReportBreadcrumb): string {
  if (crumb.category === 'interaction') return tapMessage(crumb);
  return BREADCRUMB_KIND[crumb.category] === 'custom'
    ? `${crumb.category}: ${crumb.message}`
    : crumb.message;
}

function networkRequest(request: ReportNetworkFailure, fallback: string): Json {
  const status = request.status;
  return {
    timestamp: timestamp(request.timestamp, fallback),
    url: clip(request.url, 2048),
    method: nonEmpty(request.method, 'GET', 16),
    status_code:
      typeof status === 'number' && Number.isInteger(status) && status >= 100 && status <= 599
        ? status
        : null,
    duration_ms: Math.max(0, Math.round(Number.isFinite(request.durationMs) ? request.durationMs : 0)),
  };
}

function device(report: ReportPayload, locale: string | undefined): Json {
  const { browser, platform, viewport } = report.context;
  const model = [browser?.name, browser?.version].filter((part) => part !== undefined && part.length > 0).join(' ');
  const out: Json = {
    os_name: nonEmpty(platform, 'unknown', 32),
    os_version: 'unknown',
    model: nonEmpty(model, 'browser', 64),
  };
  if (locale !== undefined && locale.length > 0 && locale.length <= 35) out.locale = locale;
  if (viewport !== undefined) out.orientation = viewport.width > viewport.height ? 'landscape' : 'portrait';
  return out;
}

/**
 * What started the report. A form report is `manual`; an error the app did
 * not ask the user about is `non_fatal`, since a page survives its errors.
 */
function trigger(report: ReportPayload): 'manual' | 'non_fatal' {
  if (report.error === null) return 'manual';
  return report.trigger === 'form' ? 'manual' : 'non_fatal';
}

/**
 * What the schema has no field for but helps whoever fixes the bug: the
 * context the app passed to `captureException`, what the SDK noticed about
 * the error (e.g. `cross-origin-script-error` when the browser hid its
 * details), and how often it happened since it was last reported.
 */
function errorDetails(error: ReportError | null, fallback: string): Json[] {
  if (error === null) return [];
  const at = timestamp(error.timestamp, fallback);
  const lines: Json[] = [];
  if (error.context !== undefined && Object.keys(error.context).length > 0) {
    lines.push({ timestamp: at, level: 'info', message: clip(`context: ${JSON.stringify(error.context)}`, 4000) });
  }
  if (error.flags !== undefined && error.flags.length > 0) {
    lines.push({ timestamp: at, level: 'info', message: clip(`flags: ${error.flags.join(', ')}`, 4000) });
  }
  if (error.occurrences !== undefined && error.occurrences > 1) {
    lines.push({ timestamp: at, level: 'info', message: `This error happened ${error.occurrences} times since it was last reported.` });
  }
  return lines;
}

/** How a report without the form came to be, since `trigger` can't say. */
const ORIGIN: Partial<Record<ReportPayload['type'], string>> = {
  automatic_error: 'Uncaught error, reported automatically by m-Seismo.',
  captured_exception: 'Handled error, reported by the app with captureException().',
  captured_message: 'Message reported by the app with captureMessage().',
};

/** Builds the `report` part. The result is valid against the v1 schema. */
export function toWireReport(report: ReportPayload, identity: WireIdentity): Json {
  const now = new Date().toISOString();
  const occurredAt = timestamp(report.context.timestamp, now);
  const fromForm = report.trigger === 'form';

  const out: Json = {
    schema_version: WIRE_SCHEMA_VERSION,
    id: UUID.test(report.reportId) ? report.reportId : identity.newId(),
    installation_id: identity.installationId,
    session_id: identity.sessionId,
    occurred_at: occurredAt,
    platform: 'web',
    sdk: { name: SDK_NAME, version: nonEmpty(report.sdkVersion, SDK_VERSION, 64) },
    environment: nonEmpty(report.context.application.environment ?? identity.environment, 'production', 64),
    release: {
      version: nonEmpty(report.context.application.version ?? identity.appVersion, 'unknown', 64),
      build: nonEmpty(report.context.application.version ?? identity.appVersion, 'unknown', 64),
    },
    trigger: trigger(report),
    auto_submitted: !fromForm,
    consent: fromForm ? 'given' : 'not_required',
    device: device(report, identity.locale),
  };

  if (report.description !== null && report.description.trim().length > 0) {
    out.user_input = { description: clip(report.description, 10000) };
  }

  if (report.error !== null) out.crash = crash(report.error);

  const crumbs = report.breadcrumbs.map((crumb) => ({
    timestamp: timestamp(crumb.timestamp, occurredAt),
    kind: BREADCRUMB_KIND[crumb.category] ?? 'custom',
    message: clip(breadcrumbMessage(crumb), 1000),
  }));
  if (report.context.url !== undefined) {
    crumbs.push({ timestamp: occurredAt, kind: 'navigation', message: clip(`Page: ${report.context.url}`, 1000) });
  }
  if (crumbs.length > 0) out.breadcrumbs = crumbs.slice(-MAX_BREADCRUMBS);

  const logs: Json[] = report.breadcrumbs
    .filter((crumb) => crumb.level === 'error' || ERROR_CATEGORIES.has(crumb.category))
    .map((crumb) => ({
      timestamp: timestamp(crumb.timestamp, occurredAt),
      level: 'error',
      message: clip(breadcrumbMessage(crumb), 4000),
    }));
  logs.push(...errorDetails(report.error, occurredAt));
  const origin = ORIGIN[report.type];
  if (origin !== undefined) logs.push({ timestamp: occurredAt, level: 'info', message: origin });
  if (logs.length > 0) out.logs = logs.slice(-MAX_LOGS);

  if (report.networkFailures.length > 0) {
    out.network_requests = report.networkFailures
      .map((request) => networkRequest(request, occurredAt))
      .slice(-MAX_REQUESTS);
    out.bodies_captured = false;
  }

  return out;
}

/** Builds the whole request; a screenshot of another type is left out. */
export function toWireRequest(report: ReportPayload, identity: WireIdentity): WireRequest {
  const shot = report.screenshot;
  return {
    reportJson: JSON.stringify(toWireReport(report, identity)),
    screenshot:
      shot !== null && WIRE_SCREENSHOT_TYPES.includes(shot.mimeType)
        ? { mimeType: shot.mimeType, dataBase64: shot.dataBase64 }
        : null,
  };
}

function base64ToBytes(data: string): Uint8Array<ArrayBuffer> {
  const binary = atob(data);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i += 1) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

/** The multipart body. The browser sets the boundary. */
export function toFormData(request: WireRequest): FormData {
  const body = new FormData();
  body.append('report', new Blob([request.reportJson], { type: 'application/json' }), 'report.json');
  if (request.screenshot !== null) {
    const extension = request.screenshot.mimeType === 'image/png' ? 'png' : 'jpg';
    body.append(
      'screenshot',
      new Blob([base64ToBytes(request.screenshot.dataBase64)], { type: request.screenshot.mimeType }),
      `screenshot.${extension}`,
    );
  }
  return body;
}
