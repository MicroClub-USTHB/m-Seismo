/**
 * Public API surface of the m-Seismo Web SDK.
 *
 * Phase 3 adds the built-in bug-reporting form: a shadow-DOM dialog opened by a
 * keyboard shortcut, a floating launcher button, or `openReportForm()`. The form
 * collects a description plus an optional screenshot, builds a report, passes it
 * through the privacy boundary, and sends it with the Phase 2 transport.
 *
 * The module is SSR-safe: importing it touches no `window`/`document`, and DOM
 * work only happens inside `init()`/`openReportForm()` when a browser exists.
 *
 * Reports reach the backend as `spec/ingestion.md` describes (see `transport/wire.ts`).
 */
import { initSdk, openForm, destroySdk } from './core/sdk';
import type { InitOptions } from './core/config';
import {
  captureException as captureExceptionImpl,
  captureMessage as captureMessageImpl,
} from './diagnostics/captureException';

export { SDK_VERSION } from './core/version';
export {
  SCHEMA_VERSION,
  DEFAULT_TIMEOUT_MS,
  DEFAULT_SHORTCUT,
  DEFAULT_LAUNCHER_LABEL,
  getConfig,
  isEnabled,
  buildReport,
  createReportId,
  getContext,
  parseShortcut,
  matchesShortcut,
} from './core/index';
export type {
  SchemaVersion,
  ReportType,
  ReportTrigger,
  ReportError,
  ReportApplication,
  ReportBrowser,
  ReportViewport,
  ReportContext,
  ReportPayload,
  ReportBreadcrumb,
  ReportBreadcrumbCategory,
  ReportNetworkFailure,
  ScreenshotAttachment,
  InitOptions,
  SdkConfig,
  PrivacyOptions,
  DiagnosticsOptions,
  DiagnosticsConfig,
  ReportingOptions,
  ReportingConfig,
  AutoReportMode,
  BeforeSendHook,
  LauncherOptions,
  LauncherPosition,
  ShortcutSpec,
  SdkEvent,
  SdkEventListener,
  BuildReportInput,
  BuildReportOptions,
  CollectedContext,
  ContextInput,
  ContextEnvironment,
} from './core/index';

export type {
  ProcessResult,
  ProcessReportInput,
  SentResult,
  SuppressedResult,
  FailedResult,
  SuppressReason,
} from './reporting/processor';
export { ReportLimiter } from './reporting/limiter';
export {
  computeFingerprint,
  normalizeMessage,
  FLAG_WEAK_FINGERPRINT,
} from './reporting/fingerprint';

export { sanitizeUrl } from './context/sanitizeUrl';
export { DEFAULT_SENSITIVE_QUERY_PARAMS, MAX_URL_LENGTH } from './context/sanitizeUrl';

export { sanitize } from './privacy/index';
export type { SanitizedReport } from './privacy/index';

export { flushOutbox, sendReport, toWireReport, toWireRequest } from './transport/index';
export type { SendOptions, WireRequest } from './transport/index';
export type { SendFailure, SendFailureKind, SendResult, SendSuccess } from './transport/index';

export interface CaptureContext {
  /** Arbitrary structured context attached to a report. */
  readonly [key: string]: unknown;
}

/**
 * Initialise the SDK. Validates and stores config and builds the DOM side
 * effects (shortcut listener, launcher, form). Invalid config logs one warning,
 * does not throw, and leaves the SDK disabled. Safe to call more than once:
 * the previous instance is torn down first.
 *
 * @returns `true` when the config was accepted.
 */
export function init(options: InitOptions): boolean {
  return initSdk(options);
}

/**
 * Open the bug-reporting form. No-op (with a warning) before a successful
 * {@link init}.
 *
 * @param _context reserved for pre-filling report context in a later phase.
 */
export function openReportForm(_context?: CaptureContext): void {
  openForm();
}

/**
 * Tear down all DOM side effects (form, launcher, shortcut) and disable the SDK.
 * Call {@link init} again to re-enable.
 */
export function destroy(): void {
  destroySdk();
}

/**
 * Capture an exception that the host application caught itself. Accepts any
 * value; it is normalized into the same shape as automatically captured
 * errors. No-op (with one warning) before a successful {@link init}, while the
 * SDK is disabled, or after {@link destroy}. Never throws.
 *
 * @param error the caught value (usually an `Error`).
 * @param context optional structured context; structurally sanitized, never mutated.
 */
export function captureException(
  error: unknown,
  context?: CaptureContext,
): void {
  captureExceptionImpl(error, context);
}

/**
 * Capture a free-form message. Recorded as a `captured_message` diagnostic and
 * (by default) sent as a report. Never throws.
 *
 * @param message the message text.
 * @param context optional structured context; structurally sanitized, never mutated.
 */
export function captureMessage(
  message: string,
  context?: CaptureContext,
): void {
  captureMessageImpl(message, context);
}
