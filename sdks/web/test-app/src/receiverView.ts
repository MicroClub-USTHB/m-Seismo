/**
 * The mock receiver stores reports as the backend receives them
 * (`spec/report.schema.json`). The test app's viewer and lab were written
 * against the SDK's own report shape; this maps a stored report back to that
 * shape for display. It is lossy: what the wire doesn't carry is rebuilt
 * (the report type) or approximated (the fingerprint is a hash of the crash).
 */
import type {
  ReportBreadcrumb,
  ReportBreadcrumbCategory,
  ReportError,
  ReportNetworkFailure,
  ReportPayload,
  ReportType,
  ScreenshotAttachment,
} from '@sdk/core/types';

type Wire = Record<string, unknown>;

function obj(value: unknown): Wire {
  return typeof value === 'object' && value !== null && !Array.isArray(value) ? (value as Wire) : {};
}

function str(value: unknown): string | undefined {
  return typeof value === 'string' ? value : undefined;
}

function list(value: unknown): Wire[] {
  return Array.isArray(value) ? value.map(obj) : [];
}

/** FNV-1a, 64 bits, as 16 hex characters. */
function hash(text: string): string {
  let h = 0xcbf29ce484222325n;
  for (let i = 0; i < text.length; i += 1) {
    h ^= BigInt(text.charCodeAt(i));
    h = (h * 0x100000001b3n) & 0xffffffffffffffffn;
  }
  return h.toString(16).padStart(16, '0');
}

const KIND_TO_CATEGORY: Record<string, ReportBreadcrumbCategory> = {
  navigation: 'navigation',
  tap: 'interaction',
};

function category(crumb: Wire): ReportBreadcrumbCategory {
  const kind = str(crumb['kind']) ?? 'custom';
  if (kind in KIND_TO_CATEGORY) return KIND_TO_CATEGORY[kind]!;
  const prefix = /^(error|unhandledrejection|captured|sdk): /.exec(str(crumb['message']) ?? '');
  return (prefix?.[1] as ReportBreadcrumbCategory | undefined) ?? 'sdk';
}

function occurrences(logs: Wire[]): number {
  for (const line of logs) {
    const match = /happened (\d+) times since/.exec(str(line['message']) ?? '');
    if (match) return Number(match[1]);
  }
  return 1;
}

function flagsOf(logs: Wire[]): string[] {
  const line = logs.find((l) => (str(l['message']) ?? '').startsWith('flags: '));
  return line === undefined ? [] : (str(line['message']) ?? '').slice('flags: '.length).split(', ');
}

function errorContext(logs: Wire[]): Record<string, never> | undefined {
  for (const line of logs) {
    const text = str(line['message']) ?? '';
    if (!text.startsWith('context: ')) continue;
    try {
      return JSON.parse(text.slice('context: '.length)) as Record<string, never>;
    } catch {
      return undefined;
    }
  }
  return undefined;
}

export interface StoredView extends ReportPayload {
  /** The report as stored by the receiver, for raw views. */
  readonly wire: Wire;
}

export function toView(stored: unknown): StoredView {
  const wire = obj(stored);
  const crash = obj(wire['crash']);
  const hasCrash = wire['crash'] !== undefined && wire['crash'] !== null;
  const logs = list(wire['logs']);
  const device = obj(wire['device']);
  const release = obj(wire['release']);
  const auto = wire['auto_submitted'] === true;
  const description = str(obj(wire['user_input'])['description']) ?? null;
  const crumbs = list(wire['breadcrumbs']);
  const page = [...crumbs].reverse().find((c) => (str(c['message']) ?? '').startsWith('Page: '));

  const stack = (Array.isArray(crash['stack_trace']) ? crash['stack_trace'] : []).filter(
    (frame): frame is string => typeof frame === 'string',
  );
  const crashType = str(crash['type']) ?? 'Error';
  const said = (text: string): boolean => logs.some((line) => (str(line['message']) ?? '').includes(text));
  const type: ReportType = !auto
    ? hasCrash
      ? 'manual_with_error'
      : 'manual'
    : said('captureMessage()')
      ? 'captured_message'
      : said('captureException()')
        ? 'captured_exception'
        : 'automatic_error';

  const context = errorContext(logs);
  const error: ReportError | null = hasCrash
    ? {
        type: crashType,
        message: str(crash['reason']) ?? '',
        stack: stack.join('\n'),
        fingerprint: hash(`${crashType}\n${stack.slice(1).join('\n') || stack.join('\n')}`),
        occurrences: occurrences(logs),
        handled: type === 'captured_exception' || type === 'captured_message',
        flags: flagsOf(logs),
        ...(context !== undefined ? { context } : {}),
      }
    : null;

  const shot = obj(wire['screenshot']);
  const screenshot: ScreenshotAttachment | null =
    wire['screenshot'] === null || wire['screenshot'] === undefined
      ? null
      : ({
          name: `screenshot.${str(shot['mimeType']) === 'image/png' ? 'png' : 'jpg'}`,
          mimeType: str(shot['mimeType']) ?? '',
          sizeBytes: typeof shot['sizeBytes'] === 'number' ? shot['sizeBytes'] : 0,
          dataBase64: str(shot['dataBase64']) ?? '',
          ...(typeof shot['dataBase64Length'] === 'number' ? { dataBase64Length: shot['dataBase64Length'] } : {}),
        } as ScreenshotAttachment);

  const breadcrumbs: ReportBreadcrumb[] = crumbs
    .filter((c) => c !== page)
    .map((c) => ({
      timestamp: str(c['timestamp']) ?? '',
      category: category(c),
      message: (str(c['message']) ?? '').replace(/^(error|unhandledrejection|captured|sdk): /, ''),
    }));

  const networkFailures: ReportNetworkFailure[] = list(wire['network_requests']).map((r) => ({
    timestamp: str(r['timestamp']) ?? '',
    method: str(r['method']) ?? 'GET',
    url: str(r['url']) ?? '',
    ...(typeof r['status_code'] === 'number' ? { status: r['status_code'] } : {}),
    durationMs: typeof r['duration_ms'] === 'number' ? r['duration_ms'] : 0,
    category: typeof r['status_code'] === 'number' ? 'http_error' : 'network_error',
  }));

  const [browserName, ...browserVersion] = (str(device['model']) ?? '').split(' ');
  const version = str(release['version']);
  const environment = str(wire['environment']);

  return {
    wire,
    schemaVersion: 2,
    sdkVersion: str(obj(wire['sdk'])['version']) ?? '',
    reportId: str(wire['id']) ?? '',
    type,
    trigger: !auto ? 'form' : type === 'automatic_error' ? 'automatic' : 'api',
    description,
    error,
    context: {
      ...(page !== undefined ? { url: (str(page['message']) ?? '').slice('Page: '.length) } : {}),
      timestamp: str(wire['occurred_at']) ?? '',
      browser: { name: browserName ?? '', version: browserVersion.join(' ') },
      platform: str(device['os_name']) ?? '',
      application: {
        ...(version !== undefined && version !== 'unknown' ? { version } : {}),
        ...(environment !== undefined ? { environment } : {}),
      },
    },
    breadcrumbs,
    networkFailures,
    screenshot,
  } as StoredView;
}
