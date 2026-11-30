/**
 * Mock-receiver client (the stand-in for the Go backend).
 *
 * Thin, typed wrapper over the `/__reset`, `/__mode`, `/__reports` and
 * `/__stats` routes. Every method rejects on a non-OK response so callers can
 * decide whether that matters (offline scenarios tolerate it).
 */

/** A stored report as returned by `/__reports` (screenshot data redacted). */
import { toView } from '../../receiverView';

export interface StoredScreenshotMeta {
  readonly name: string;
  readonly mimeType: string;
  readonly sizeBytes: number;
  readonly dataBase64Length?: number;
}

export interface StoredError {
  readonly type?: string;
  readonly message?: string;
  readonly stack?: string;
  readonly flags?: readonly string[];
  readonly handled?: boolean;
  readonly context?: Record<string, unknown>;
  readonly fingerprint?: string;
  readonly occurrences?: number;
}

export interface StoredReport {
  readonly schemaVersion?: number;
  readonly sdkVersion?: string;
  readonly reportId?: string;
  readonly type?: string;
  readonly trigger?: string;
  readonly description?: string | null;
  readonly error?: StoredError | null;
  readonly context?: Record<string, unknown>;
  readonly breadcrumbs?: readonly unknown[];
  readonly networkFailures?: readonly unknown[];
  readonly screenshot?: StoredScreenshotMeta | null;
  readonly [key: string]: unknown;
}

export interface ReportsResponse {
  readonly count: number;
  readonly reports: StoredReport[];
}

export interface ReceiverStats {
  readonly mode: string;
  readonly preflightCount: number;
  readonly requestCount: number;
  readonly storedCount: number;
  readonly byType: Record<string, number>;
  readonly byFingerprint: Record<string, number>;
}

export type ReceiverMode =
  | 'ok'
  | 'fail500'
  | 'fail413'
  | 'slow'
  | 'offline'
  | 'rateLimited';

export class ReceiverClient {
  constructor(readonly base: string) {}

  private async request(path: string, init?: RequestInit): Promise<Response> {
    const response = await fetch(`${this.base}${path}`, init);
    return response;
  }

  /** Clears stored reports + counters and resets mode to `ok`. */
  async reset(): Promise<void> {
    const response = await this.request('/__reset', { method: 'POST' });
    if (!response.ok) throw new Error(`receiver reset failed: HTTP ${response.status}`);
  }

  async health(): Promise<boolean> {
    try {
      const response = await this.request('/__health');
      return response.ok;
    } catch {
      return false;
    }
  }

  async setMode(mode: ReceiverMode, opts: { delayMs?: number } = {}): Promise<void> {
    const body: Record<string, unknown> = { mode };
    if (opts.delayMs !== undefined) body['delayMs'] = opts.delayMs;
    const response = await this.request('/__mode', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    if (!response.ok) throw new Error(`receiver setMode(${mode}) failed: HTTP ${response.status}`);
  }

  /** Stored reports, shown in the SDK's own shape (see `receiverView.ts`). */
  async getReports(options: { full?: boolean; type?: string } = {}): Promise<ReportsResponse> {
    const params = new URLSearchParams();
    if (options.full) params.set('full', '1');
    const suffix = params.size > 0 ? `?${params.toString()}` : '';
    const response = await this.request(`/__reports${suffix}`);
    if (!response.ok) throw new Error(`receiver getReports failed: HTTP ${response.status}`);
    const body = (await response.json()) as { reports: unknown[] };
    let reports = body.reports.map((report) => toView(report) as unknown as StoredReport);
    if (options.type !== undefined) reports = reports.filter((report) => report.type === options.type);
    return { count: reports.length, reports };
  }

  async getStats(): Promise<ReceiverStats> {
    const response = await this.request('/__stats');
    if (!response.ok) throw new Error(`receiver getStats failed: HTTP ${response.status}`);
    const stats = (await response.json()) as Omit<ReceiverStats, 'byType' | 'byFingerprint'>;
    const byType: Record<string, number> = {};
    const byFingerprint: Record<string, number> = {};
    for (const report of (await this.getReports()).reports) {
      const type = report.type ?? 'unknown';
      byType[type] = (byType[type] ?? 0) + 1;
      const fingerprint = report.error?.fingerprint;
      if (fingerprint !== undefined) byFingerprint[fingerprint] = (byFingerprint[fingerprint] ?? 0) + 1;
    }
    return { ...stats, byType, byFingerprint };
  }
}
