/**
 * Local mock ingest receiver — Phase 2.
 *
 * A tiny Node HTTP server that answers like the m-Seismo ingestion API
 * (`spec/ingestion.md`). It exists ONLY so the browser
 * can make real cross-origin requests during development and e2e tests. It is
 * NOT the real backend and encodes unverified assumptions.
 *
 * Endpoints:
 *   OPTIONS *              CORS preflight (counted)
 *   GET  /__health         200 {ok:true}             (used by Playwright webServer)
 *   GET  /__reports        {count, reports:[...]}    (inspect stored reports)
 *                          Add ?full=1 to include screenshot base64 data;
 *                          by default screenshot.dataBase64 is replaced with
 *                          screenshot.dataBase64Length to keep responses small.
 *                          Add ?type=non_fatal to filter by trigger.
 *   GET  /__stats          {preflightCount, requestCount, storedCount, mode,
 *                           byTrigger}
 *   GET  /__viewer         a self-contained HTML page that renders the stored
 *                          reports readably (no external assets). Screenshot
 *                          base64 is shown as metadata only. Presentation of the
 *                          payload, never an edit of it.
 *   POST /__reset          clear reports + counters, mode -> "ok"
 *   POST /__mode           {mode, delayMs?} where mode is
 *                          ok|fail500|fail413|slow|offline|rateLimited; delayMs overrides
 *                          the slow-mode delay for this session (reset restores
 *                          the default)
 *   POST /api/reports      multipart/form-data with a `report` part valid
 *                          against spec/report.schema.json and an optional
 *                          JPEG or PNG `screenshot` part; stores it once per
 *                          report ID and answers 202 {id, status}
 *                          Other methods => 405 (Allow: POST, OPTIONS)
 *   GET  /cross-origin-script.js
 *                          JS that throws on load, served WITHOUT CORS headers so
 *                          a cross-origin <script> load yields only a generic
 *                          "Script error." in the host page (Phase 5.2 test)
 *
 * Phase 5.3 network-diagnostics helper routes (all CORS-enabled unless noted):
 *   GET  /api/status/:code  respond with the given HTTP status (e.g. /api/status/500)
 *   GET|POST /api/echo      echo the request method + JSON body back (200)
 *   GET  /api/slow          delay `?ms=` ms (default 1200), then 200 {ok:true}
 *   GET  /api/no-cors       served WITHOUT CORS headers (triggers a fetch
 *                           network_error, or an opaque_response with mode:'no-cors')
 *   GET  /api/drop          destroy the socket with no response (network_error)
 *
 * Config via env:
 *   PORT            (default 4010)
 *   ALLOWED_ORIGIN  (default http://localhost:5173)
 *   MAX_BYTES       (default 4194304, i.e. 4 MiB, to allow inline screenshots)
 *   MAX_REPORTS     (default 100)
 *   SLOW_DELAY_MS   (default 7000, deliberately below the SDK's default 10s
 *                    timeout so slow-mode is a *delayed success*; pass a larger
 *                    delayMs to /__mode to exercise the timeout path)
 */
import http from 'node:http';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import Ajv2020 from 'ajv/dist/2020.js';

const PORT = Number(process.env.PORT ?? 4010);
const ALLOWED_ORIGIN = process.env.ALLOWED_ORIGIN ?? 'http://localhost:5173';
const MAX_BYTES = Number(process.env.MAX_BYTES ?? 4_194_304);
const MAX_REPORTS = Number(process.env.MAX_REPORTS ?? 100);
const SLOW_DELAY_MS = Number(process.env.SLOW_DELAY_MS ?? 7_000);

const VALID_MODES = new Set(['ok', 'fail500', 'fail413', 'slow', 'offline', 'rateLimited']);

/** @type {Map<string, object>} */
const reports = new Map();
let mode = 'ok';
let slowDelayMs = SLOW_DELAY_MS;
let preflightCount = 0;
let requestCount = 0;

function setCors(res) {
  res.setHeader('Access-Control-Allow-Origin', ALLOWED_ORIGIN);
  res.setHeader('Access-Control-Allow-Methods', 'POST, OPTIONS');
  res.setHeader(
    'Access-Control-Allow-Headers',
    'Content-Type, Authorization',
  );
  res.setHeader('Access-Control-Max-Age', '600');
  res.setHeader('Vary', 'Origin');
}

function sendJson(res, status, body) {
  setCors(res);
  res.statusCode = status;
  res.setHeader('Content-Type', 'application/json');
  res.end(JSON.stringify(body));
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let size = 0;
    let tooLarge = false;
    req.on('data', (chunk) => {
      size += chunk.length;
      if (size > MAX_BYTES) {
        tooLarge = true;
        return;
      }
      chunks.push(chunk);
    });
    req.on('end', () => {
      if (tooLarge) {
        reject(Object.assign(new Error('payload too large'), { code: 413 }));
        return;
      }
      const body = Buffer.concat(chunks);
      resolve(req.rawBody ? body : body.toString('utf8'));
    });
    req.on('error', reject);
  });
}

const ALLOWED_SCREENSHOT_MIME = new Set(['image/png', 'image/jpeg']);

/**
 * Returns a copy of the report with the screenshot's base64 payload replaced by
 * its length, so `/__reports` stays readable. Use `/__reports?full=1` for the raw
 * stored object.
 */
function redactScreenshot(report) {
  const screenshot = report?.screenshot;
  if (typeof screenshot !== 'object' || screenshot === null) return report;
  const { dataBase64, ...rest } = screenshot;
  return {
    ...report,
    screenshot: {
      ...rest,
      dataBase64Length: typeof dataBase64 === 'string' ? dataBase64.length : 0,
    },
  };
}

// --- Schema validation -------------------------------------------------------
// spec/report.schema.json is the contract every SDK and the backend share. ajv
// is a devDependency of the SDK workspace; the receiver is a dev tool, never
// shipped.
const SCHEMA_PATH = new URL('../../../../spec/report.schema.json', import.meta.url);
const schema = JSON.parse(readFileSync(fileURLToPath(SCHEMA_PATH), 'utf8'));
const validateSchema = new Ajv2020({ allErrors: true, strict: false }).compile(schema);

/** Validates the `report` part. Returns an error string or null. */
function validateReport(report) {
  if (typeof report !== 'object' || report === null) return 'report must be a JSON object';
  if (report.schema_version !== 1) {
    return `schema_version ${JSON.stringify(report.schema_version)} is not supported`;
  }
  if (!validateSchema(report)) {
    const first = validateSchema.errors?.[0];
    const where = first?.instancePath && first.instancePath.length > 0 ? first.instancePath : '/';
    return `${where} ${first?.message ?? 'is invalid'}`;
  }
  return null;
}

/** Reads the multipart body like the backend: a `report` part and an optional `screenshot`. */
async function readParts(req, raw) {
  const contentType = req.headers['content-type'] ?? '';
  if (!contentType.toLowerCase().startsWith('multipart/form-data')) {
    return { status: 400, code: 'invalid_request', message: 'the body must be multipart/form-data' };
  }
  let form;
  try {
    form = await new Request('http://receiver.local/', {
      method: 'POST',
      headers: { 'content-type': contentType },
      body: raw,
    }).formData();
  } catch {
    return { status: 400, code: 'invalid_request', message: 'the multipart body could not be read' };
  }
  const part = form.get('report');
  if (part === null) return { status: 400, code: 'invalid_request', message: 'the report part is missing' };
  let report;
  try {
    report = JSON.parse(typeof part === 'string' ? part : await part.text());
  } catch {
    return { status: 400, code: 'invalid_report', message: 'the report part is not valid JSON' };
  }
  const shot = form.get('screenshot');
  let screenshot = null;
  if (shot !== null && typeof shot !== 'string') {
    if (!ALLOWED_SCREENSHOT_MIME.has(shot.type)) {
      return { status: 415, code: 'unsupported_media_type', message: 'the screenshot must be JPEG or PNG' };
    }
    const bytes = Buffer.from(await shot.arrayBuffer());
    screenshot = { mimeType: shot.type, sizeBytes: bytes.length, dataBase64: bytes.toString('base64') };
  }
  return { report, screenshot };
}

async function handleIngest(req, res) {
  requestCount += 1;

  if (mode === 'offline') {
    req.socket.destroy();
    return;
  }
  if (mode === 'fail500') {
    sendJson(res, 500, { code: 'unavailable', message: 'simulated server error' });
    return;
  }
  if (mode === 'fail413') {
    sendJson(res, 413, { code: 'too_large', message: 'payload too large (simulated)' });
    return;
  }
  if (mode === 'rateLimited') {
    res.setHeader('Retry-After', '1');
    sendJson(res, 429, { code: 'rate_limited', message: 'rate limited (simulated)' });
    return;
  }
  if (mode === 'slow') {
    await new Promise((resolve) => setTimeout(resolve, slowDelayMs));
  }

  let raw;
  try {
    req.rawBody = true;
    raw = await readBody(req);
  } catch (error) {
    if (error && error.code === 413) {
      sendJson(res, 413, { code: 'too_large', message: 'payload too large' });
      return;
    }
    sendJson(res, 400, { code: 'invalid_request', message: 'could not read request body' });
    return;
  }

  const parts = await readParts(req, raw);
  if (parts.status !== undefined) {
    sendJson(res, parts.status, { code: parts.code, message: parts.message });
    return;
  }

  const validationError = validateReport(parts.report);
  if (validationError) {
    sendJson(res, 400, { code: 'invalid_report', message: validationError });
    return;
  }

  const id = parts.report.id.toLowerCase();
  // Idempotency: the same report ID is stored once and answered the same way.
  if (reports.has(id)) {
    sendJson(res, 202, { id, status: 'accepted' });
    return;
  }

  if (reports.size >= MAX_REPORTS) {
    sendJson(res, 429, { code: 'rate_limited', message: 'too many stored reports (mock limit)' });
    return;
  }

  const authorization = req.headers.authorization;
  reports.set(id, {
    ...parts.report,
    screenshot: parts.screenshot,
    received: { authorization: typeof authorization === 'string' ? authorization : null },
  });
  sendJson(res, 202, { id, status: 'accepted' });
}

// --- /__viewer: a self-contained, read-only HTML view of stored reports -----
// Every value is HTML-escaped before it reaches the page, so a report whose
// description contains a <script> tag is rendered as inert text. No external
// assets are referenced; the styling is inlined so the page works offline.

function escapeHtml(value) {
  return String(value).replace(
    /[&<>"']/g,
    (char) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[char],
  );
}

function presentTrigger(report) {
  const labels = { manual: 'Manual report', non_fatal: 'Non-fatal error', crash: 'Crash' };
  const label = labels[report?.trigger] ?? `Report (${String(report?.trigger)})`;
  return report?.auto_submitted ? `${label}, sent automatically` : label;
}

function renderReportSection(report) {
  const crash = report?.crash;
  const device = report?.device ?? {};
  const breadcrumbs = Array.isArray(report?.breadcrumbs) ? report.breadcrumbs : [];
  const logs = Array.isArray(report?.logs) ? report.logs : [];
  const network = Array.isArray(report?.network_requests) ? report.network_requests : [];
  const screenshot = report?.screenshot;

  const kv = (rows) =>
    `<dl class="kv">${rows
      .map(
        ([key, value]) =>
          `<dt>${escapeHtml(key)}</dt><dd>${value === undefined || value === null || value === '' ? '<span class="absent">not available</span>' : escapeHtml(value)}</dd>`,
      )
      .join('')}</dl>`;

  const list = (items, empty) =>
    items.length === 0
      ? `<p class="absent">${empty}</p>`
      : `<ol class="crumbs">${items
          .map(
            (item) =>
              `<li><span class="cat">${escapeHtml(item?.kind ?? item?.level ?? '?')}</span> ${escapeHtml(item?.message ?? '')}</li>`,
          )
          .join('')}</ol>`;

  const net =
    network.length === 0
      ? '<p class="absent">No network requests.</p>'
      : `<table class="net"><thead><tr><th>Method</th><th>URL</th><th>Status</th><th>ms</th></tr></thead><tbody>${network
          .map(
            (request) =>
              `<tr><td>${escapeHtml(request?.method ?? '')}</td><td class="mono">${escapeHtml(request?.url ?? '')}</td><td>${escapeHtml(request?.status_code ?? '—')}</td><td>${escapeHtml(request?.duration_ms ?? '—')}</td></tr>`,
          )
          .join('')}</tbody></table>`;

  const screenshotBlock =
    typeof screenshot !== 'object' || screenshot === null
      ? '<p class="absent">No screenshot attached.</p>'
      : kv([
          ['MIME type', screenshot.mimeType],
          ['Size', `${screenshot.sizeBytes ?? 0} bytes`],
          ['Data', screenshot.dataBase64 === undefined ? 'stripped' : 'present'],
        ]);

  return `
  <article class="report">
    <header><span class="badge">${escapeHtml(presentTrigger(report))}</span> <strong>${escapeHtml(report?.id ?? '(no id)')}</strong> <span class="absent">${escapeHtml(report?.occurred_at ?? '')}</span></header>
    <h3>Description</h3>
    <p>${report?.user_input?.description ? escapeHtml(report.user_input.description) : '<span class="absent">(no description)</span>'}</p>
    <h3>Error</h3>
    ${
      crash === null || crash === undefined
        ? '<p class="absent">No error attached.</p>'
        : kv([
            ['Type', crash.type],
            ['Reason', crash.reason],
          ]) + `<pre class="stack">${escapeHtml((crash.stack_trace ?? []).join('\n'))}</pre>`
    }
    <h3>Context</h3>
    ${kv([
      ['Browser', device.model],
      ['Platform', device.os_name],
      ['Locale', device.locale],
      ['Orientation', device.orientation],
      ['App version', report?.release?.version],
      ['Environment', report?.environment],
      ['Installation', report?.installation_id],
      ['SDK key', report?.received?.authorization ? 'sent' : 'none'],
    ])}
    <h3>Breadcrumbs (${breadcrumbs.length})</h3>
    ${list(breadcrumbs, 'No breadcrumbs.')}
    <h3>Logs (${logs.length})</h3>
    ${list(logs, 'No logs.')}
    <h3>Network requests (${network.length})</h3>
    ${net}
    <h3>Screenshot</h3>
    ${screenshotBlock}
  </article>`;
}

function renderViewerPage(stored, currentMode) {
  const body =
    stored.length === 0
      ? '<p class="absent">No reports stored yet. Send one from the test app, then reload.</p>'
      : stored.map(renderReportSection).join('');
  return `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>m-Seismo mock receiver — stored reports (${stored.length})</title>
<style>
:root{--bg:#f5f6f8;--panel:#fff;--fg:#14161a;--muted:#5b6470;--border:#d7dbe2;--accent:#2f6fed;--code:#0f1115;--codefg:#d6dae0;}
@media (prefers-color-scheme: dark){:root{--bg:#14161a;--panel:#1d2026;--fg:#eef1f5;--muted:#9aa4b2;--border:#333a44;--accent:#6da1ff;--code:#0b0d11;}}
*{box-sizing:border-box;}body{margin:0;background:var(--bg);color:var(--fg);font:14px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;}
header.page{padding:16px 20px;background:var(--panel);border-bottom:1px solid var(--border);display:flex;flex-wrap:wrap;gap:8px;align-items:center;}
header.page h1{font-size:16px;margin:0;}
main{max-width:900px;margin:0 auto;padding:20px;}
.report{background:var(--panel);border:1px solid var(--border);border-radius:10px;padding:16px;margin-bottom:16px;}
.report header{display:flex;flex-wrap:wrap;gap:8px;align-items:baseline;margin-bottom:8px;}
.report h3{margin:16px 0 6px;font-size:13px;text-transform:uppercase;letter-spacing:.03em;color:var(--muted);}
.badge{background:#dbe7fb;color:#1a3f7a;border-radius:999px;padding:1px 8px;font-size:12px;font-weight:700;}
.absent{color:var(--muted);font-style:italic;}
.kv{display:grid;grid-template-columns:minmax(120px,max-content) 1fr;gap:2px 16px;margin:0;}
.kv dt{color:var(--muted);}.kv dd{margin:0;word-break:break-word;}
.mono,pre{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;}
pre.stack{background:var(--code);color:var(--codefg);padding:10px;border-radius:6px;font-size:12px;overflow:auto;max-height:260px;white-space:pre-wrap;word-break:break-word;}
.crumbs{margin:0;padding-left:18px;}.crumbs .cat{font-weight:700;color:var(--accent);}
table.net{border-collapse:collapse;width:100%;font-size:13px;}table.net th,table.net td{border:1px solid var(--border);padding:4px 6px;text-align:left;}
a{color:var(--accent);}
</style></head>
<body>
<header class="page"><h1>Mock receiver — stored reports</h1><span class="badge">${stored.length} stored</span><span class="absent">mode: ${escapeHtml(currentMode)}</span><a href="/__reports?full=1" style="margin-left:auto">Raw JSON</a></header>
<main>${body}</main>
</body></html>`;
}

const server = http.createServer((req, res) => {
  const url = new URL(req.url ?? '/', 'http://localhost');
  const { pathname } = url;
  const method = req.method ?? 'GET';

  // CORS preflight for every path.
  if (method === 'OPTIONS') {
    preflightCount += 1;
    setCors(res);
    res.statusCode = 204;
    res.end();
    return;
  }

  if (method === 'GET' && pathname === '/__health') {
    sendJson(res, 200, { ok: true });
    return;
  }

  // Deliberately served WITHOUT any CORS headers so that a cross-origin
  // <script src> load that throws produces only a generic "Script error."
  // message in the host page. Used by the Phase 5.2 diagnostics test.
  if (method === 'GET' && pathname === '/cross-origin-script.js') {
    res.statusCode = 200;
    res.setHeader('Content-Type', 'application/javascript');
    res.end(
      'throw new Error("m-seismo cross-origin script failure");\n',
    );
    return;
  }

  if (method === 'GET' && pathname === '/__reports') {
    const full = url.searchParams.get('full') === '1';
    const typeFilter = url.searchParams.get('type');
    let stored = Array.from(reports.values());
    if (typeFilter !== null) {
      stored = stored.filter((report) => report.trigger === typeFilter);
    }
    stored = stored.map((report) => (full ? report : redactScreenshot(report)));
    sendJson(res, 200, { count: stored.length, reports: stored });
    return;
  }

  if (method === 'GET' && pathname === '/__stats') {
    const byTrigger = {};
    for (const report of reports.values()) {
      const trigger = typeof report.trigger === 'string' ? report.trigger : '?';
      byTrigger[trigger] = (byTrigger[trigger] ?? 0) + 1;
    }
    sendJson(res, 200, {
      mode,
      preflightCount,
      requestCount,
      storedCount: reports.size,
      byTrigger,
    });
    return;
  }

  if (method === 'GET' && pathname === '/__viewer') {
    res.statusCode = 200;
    res.setHeader('Content-Type', 'text/html; charset=utf-8');
    res.end(renderViewerPage(Array.from(reports.values()), mode));
    return;
  }

  if (method === 'POST' && pathname === '/__reset') {
    reports.clear();
    preflightCount = 0;
    requestCount = 0;
    mode = 'ok';
    slowDelayMs = SLOW_DELAY_MS;
    sendJson(res, 200, { ok: true, mode });
    return;
  }

  if (method === 'POST' && pathname === '/__mode') {
    void readBody(req)
      .then((raw) => {
        let body;
        try {
          body = JSON.parse(raw);
        } catch {
          sendJson(res, 400, { message: 'body must be valid JSON' });
          return;
        }
        if (!VALID_MODES.has(body?.mode)) {
          sendJson(res, 400, {
            message: `mode must be one of: ${Array.from(VALID_MODES).join(', ')}`,
          });
          return;
        }
        if (body.delayMs !== undefined) {
          if (typeof body.delayMs !== 'number' || !Number.isFinite(body.delayMs) || body.delayMs < 0) {
            sendJson(res, 400, { message: 'delayMs must be a non-negative number' });
            return;
          }
          slowDelayMs = body.delayMs;
        }
        mode = body.mode;
        sendJson(res, 200, { ok: true, mode, slowDelayMs });
      })
      .catch(() => sendJson(res, 400, { message: 'could not read request body' }));
    return;
  }

  if (method === 'POST' && pathname === '/api/reports') {
    void handleIngest(req, res);
    return;
  }

  // --- Phase 5.3 network-diagnostics helper routes ------------------------

  // /api/status/:code — reply with the requested status code.
  const statusMatch = /^\/api\/status\/(\d{3})$/.exec(pathname);
  if (statusMatch && (method === 'GET' || method === 'POST')) {
    const code = Number(statusMatch[1]);
    sendJson(res, code, { requestedStatus: code, ok: code < 400 });
    return;
  }

  // /api/echo — reflect the request back (used to prove a successful call is
  // NOT recorded as a failure).
  if ((method === 'GET' || method === 'POST') && pathname === '/api/echo') {
    void readBody(req)
      .then((raw) => {
        let body = null;
        if (raw.length > 0) {
          try {
            body = JSON.parse(raw);
          } catch {
            body = raw;
          }
        }
        sendJson(res, 200, { ok: true, method, body });
      })
      .catch(() => sendJson(res, 200, { ok: true, method, body: null }));
    return;
  }

  // /api/slow — delay, then respond. `?ms=` overrides the default delay;
  // `?status=` (100–599) overrides the response status so a *slow failing*
  // request can be exercised (used by the E11 lab scenario).
  if (method === 'GET' && pathname === '/api/slow') {
    const requested = Number(url.searchParams.get('ms'));
    const delay = Number.isFinite(requested) && requested >= 0 ? requested : 1_200;
    const requestedStatus = Number(url.searchParams.get('status'));
    const status =
      Number.isInteger(requestedStatus) && requestedStatus >= 100 && requestedStatus <= 599
        ? requestedStatus
        : 200;
    void new Promise((resolve) => setTimeout(resolve, delay)).then(() => {
      sendJson(res, status, { ok: status < 400, delayedMs: delay, status });
    });
    return;
  }

  // /api/no-cors — success status, but deliberately NO CORS headers. A normal
  // cross-origin fetch rejects with a TypeError (network_error); a
  // mode:'no-cors' fetch yields an opaque response (status 0).
  if (method === 'GET' && pathname === '/api/no-cors') {
    res.statusCode = 200;
    res.setHeader('Content-Type', 'application/json');
    res.end(JSON.stringify({ ok: true }));
    return;
  }

  // /api/drop — accept the connection then destroy it with no response, so the
  // browser surfaces a network error (TypeError).
  if (method === 'GET' && pathname === '/api/drop') {
    req.socket.destroy();
    return;
  }

  // ------------------------------------------------------------------------

  if (pathname === '/api/reports') {
    // The report endpoint is POST-only. Answer a wrong method explicitly so a
    // direct browser visit (`GET`) is self-explanatory rather than a bare 404.
    res.setHeader('Allow', 'POST, OPTIONS');
    sendJson(res, 405, { message: `method ${method} not allowed; use POST` });
    return;
  }

  sendJson(res, 404, { message: `no route for ${method} ${pathname}` });
});

server.listen(PORT, () => {
  // eslint-disable-next-line no-console -- server startup notice.
  console.log(
    `[mock-receiver] listening on http://localhost:${PORT} (origin ${ALLOWED_ORIGIN})`,
  );
});
