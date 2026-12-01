/**
 * Reports that could not be sent (offline, backend down), kept in
 * `localStorage` and sent again later with the same bytes, so the backend
 * still stores each report once.
 *
 * Best effort: without storage, or when it is full, the report is dropped.
 * The outbox holds at most {@link MAX_OUTBOX} reports, oldest dropped first.
 */
import { storage } from './identity';
import type { WireRequest } from './wire';

const OUTBOX_KEY = 'mseismo:outbox';
export const MAX_OUTBOX = 10;

function isWireRequest(value: unknown): value is WireRequest {
  if (typeof value !== 'object' || value === null) return false;
  const v = value as { reportJson?: unknown; screenshot?: unknown };
  if (typeof v.reportJson !== 'string') return false;
  if (v.screenshot === null) return true;
  const s = v.screenshot as { mimeType?: unknown; dataBase64?: unknown } | undefined;
  return typeof s?.mimeType === 'string' && typeof s.dataBase64 === 'string';
}

export function readOutbox(): WireRequest[] {
  try {
    const raw = storage()?.getItem(OUTBOX_KEY);
    if (raw === null || raw === undefined) return [];
    const parsed: unknown = JSON.parse(raw);
    return Array.isArray(parsed) ? parsed.filter(isWireRequest) : [];
  } catch {
    return [];
  }
}

function write(items: readonly WireRequest[]): boolean {
  const store = storage();
  if (store === null) return false;
  try {
    if (items.length === 0) store.removeItem(OUTBOX_KEY);
    else store.setItem(OUTBOX_KEY, JSON.stringify(items));
    return true;
  } catch {
    return false;
  }
}

/** Replaces the outbox. Without room, screenshots are dropped first. */
export function writeOutbox(items: readonly WireRequest[]): void {
  const kept = items.slice(-MAX_OUTBOX);
  if (write(kept)) return;
  write(kept.map((item) => ({ reportJson: item.reportJson, screenshot: null })));
}

function reportId(request: WireRequest): string | undefined {
  try {
    const id = (JSON.parse(request.reportJson) as { id?: unknown }).id;
    return typeof id === 'string' ? id.toLowerCase() : undefined;
  } catch {
    return undefined;
  }
}

/** Drops kept copies of a report the backend has now accepted. */
export function forget(request: WireRequest): void {
  const id = reportId(request);
  if (id === undefined) return;
  const items = readOutbox();
  const kept = items.filter((item) => reportId(item) !== id);
  if (kept.length !== items.length) writeOutbox(kept);
}

export function enqueue(request: WireRequest): void {
  const items = readOutbox().filter((item) => item.reportJson !== request.reportJson);
  writeOutbox([...items, request]);
}
