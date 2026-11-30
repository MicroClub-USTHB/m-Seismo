/**
 * Helpers for reading what the mock receiver stored: reports in the ingestion
 * format (`spec/report.schema.json`), plus the screenshot part.
 */
import type { APIRequestContext } from '@playwright/test';

export const RECEIVER = 'http://localhost:4010';

export interface StoredReport {
  readonly schema_version: number;
  readonly id: string;
  readonly installation_id: string;
  readonly session_id: string;
  readonly occurred_at: string;
  readonly platform: string;
  readonly sdk: { readonly name: string; readonly version: string };
  readonly environment: string;
  readonly release: { readonly version: string; readonly build: string };
  readonly trigger: 'manual' | 'non_fatal' | 'crash';
  readonly auto_submitted?: boolean;
  readonly consent?: string;
  readonly user_input?: { readonly description?: string };
  readonly device: {
    readonly os_name: string;
    readonly os_version: string;
    readonly model: string;
    readonly locale?: string;
    readonly orientation?: string;
  };
  readonly crash?: { readonly type: string; readonly reason?: string; readonly stack_trace: string[] };
  readonly breadcrumbs?: { readonly timestamp: string; readonly kind: string; readonly message: string }[];
  readonly logs?: { readonly timestamp: string; readonly level?: string; readonly message: string }[];
  readonly network_requests?: {
    readonly timestamp: string;
    readonly url: string;
    readonly method: string;
    readonly status_code: number | null;
    readonly duration_ms: number;
  }[];
  readonly screenshot: {
    readonly mimeType: string;
    readonly sizeBytes: number;
    readonly dataBase64?: string;
    readonly dataBase64Length?: number;
  } | null;
  readonly received: { readonly authorization: string | null };
}

export async function storedReports(
  request: APIRequestContext,
  query = '',
): Promise<{ count: number; reports: StoredReport[] }> {
  return (await request.get(`${RECEIVER}/__reports${query}`)).json();
}

/** The page URL the report was sent from (its last navigation breadcrumb). */
export function pageUrl(report: StoredReport): string | undefined {
  const crumb = [...(report.breadcrumbs ?? [])].reverse().find((c) => c.message.startsWith('Page: '));
  return crumb?.message.slice('Page: '.length);
}

export function description(report: StoredReport): string | undefined {
  return report.user_input?.description;
}

/** Every text a report carries, for "this never leaks" checks. */
export function allText(report: StoredReport): string {
  return JSON.stringify(report);
}
