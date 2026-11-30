/**
 * Installation and session IDs sent with every report.
 *
 * The installation ID is a random UUID kept in `localStorage`, so reports from
 * the same browser can be grouped. It is never derived from the person or the
 * device. Without storage (private mode, blocked site data) it lasts for the
 * page's lifetime. The session ID is new on every page load.
 */
import { createReportId } from '../core/reportBuilder';

const INSTALLATION_KEY = 'mseismo:installation_id';
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

let installationId: string | null = null;
let sessionId: string | null = null;

/** The page's storage, or null without a DOM or when site data is blocked. */
export function storage(): Storage | null {
  try {
    const page = (globalThis as { window?: { localStorage?: Storage } }).window;
    return page?.localStorage ?? null;
  } catch {
    return null;
  }
}

export function getInstallationId(): string {
  if (installationId !== null) return installationId;
  const store = storage();
  try {
    const saved = store?.getItem(INSTALLATION_KEY);
    if (saved !== null && saved !== undefined && UUID.test(saved)) {
      installationId = saved;
      return saved;
    }
  } catch {
    // Unreadable storage: use an ID for this page only.
  }
  installationId = createReportId();
  try {
    store?.setItem(INSTALLATION_KEY, installationId);
  } catch {
    // Storage full or blocked: the ID still works for this page.
  }
  return installationId;
}

export function getSessionId(): string {
  sessionId ??= createReportId();
  return sessionId;
}

/** Tests only: forget the cached IDs. */
export function resetIdentity(): void {
  installationId = null;
  sessionId = null;
}
