// Thin fetch wrapper for the m-Seismo backend (backend/docs/gitlab-bitbucket.md,
// backend/bruno). Every request/response body is JSON; errors are always
// `{"error": "..."}` (backend/bruno/collection.bru).
import { dispositionFilename } from './download'

const BASE_URL = import.meta.env.VITE_API_BASE_URL ?? 'http://localhost:8080/api/v1'

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

let authToken: string | null = null

/** Sets the bearer token every subsequent request carries. */
export function setAuthToken(token: string | null) {
  authToken = token
}

function send(path: string, init?: RequestInit): Promise<Response> {
  const headers = new Headers(init?.headers)
  if (!headers.has('Accept')) headers.set('Accept', 'application/json')
  if (init?.body) headers.set('Content-Type', 'application/json')
  if (authToken) headers.set('Authorization', `Bearer ${authToken}`)

  return fetch(`${BASE_URL}${path}`, { ...init, headers })
}

/** Reads a JSON response, or throws an ApiError with the backend's message. */
async function parse<T>(res: Response): Promise<T> {
  if (res.status === 204) return undefined as T

  const text = await res.text()
  // Errors can come from a proxy or the router as plain text ("404 page not
  // found"), so a body that is not JSON must not hide the status.
  let data: { error?: string } | null = null
  try {
    data = text ? JSON.parse(text) : null
  } catch {
    if (res.ok) throw new ApiError(res.status, 'the server sent an invalid response')
  }

  if (!res.ok) {
    throw new ApiError(res.status, (data && data.error) || `request failed with status ${res.status}`)
  }
  return data as T
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  return parse<T>(await send(path, init))
}

/** A file sent by the backend, with the name it suggests, if any. */
export interface DownloadedFile {
  blob: Blob
  filename: string | null
}

export const api = {
  get: <T>(path: string) => request<T>(path),
  post: <T>(path: string, body?: unknown) =>
    request<T>(path, { method: 'POST', body: body !== undefined ? JSON.stringify(body) : undefined }),
  patch: <T>(path: string, body?: unknown) =>
    request<T>(path, { method: 'PATCH', body: body !== undefined ? JSON.stringify(body) : undefined }),
  put: <T>(path: string, body?: unknown) =>
    request<T>(path, { method: 'PUT', body: body !== undefined ? JSON.stringify(body) : undefined }),
  delete: <T>(path: string) => request<T>(path, { method: 'DELETE' }),
  /** Fetches a file. An `<a href>` cannot do this, it would not carry the
   * bearer token. Errors are still JSON, like every other call. */
  download: async (path: string): Promise<DownloadedFile> => {
    const res = await send(path, { headers: { Accept: '*/*' } })
    if (!res.ok) return parse<never>(res)
    return { blob: await res.blob(), filename: dispositionFilename(res.headers.get('Content-Disposition')) }
  },
}

export interface Owner {
  id: string
  email: string
  name: string
  created_at: string
  updated_at: string
}

export interface Token {
  access_token: string
  token_type: string
  expires_at: string
}

export interface SessionResponse {
  owner: Owner
  token: Token
}

export type Tracker = 'github' | 'gitlab' | 'bitbucket'
export type Platform = 'web' | 'ios' | 'android'

export interface App {
  id: string
  name: string
  platform: Platform
  bundle_id: string
  created_at: string
  updated_at: string
}

export interface Connection {
  id: string
  app_id: string
  tracker: Tracker
  account_login: string
  account_type: string
  suspended_at: string | null
  created_at: string
  updated_at: string
}

export interface ConnectionRepository {
  full_name: string
  private: boolean
  url: string
}

export interface CredentialStatus {
  tracker: Tracker
  configured: boolean
  client_id?: string
}

export interface Project {
  id: string
  name: string
  slug: string
  created_at: string
  updated_at: string
}

export interface AppProjectLink {
  id: string
  name: string
  slug: string
}

/** An app linked to a project (GET /projects/{id}/apps) — a platform
 * build sharing that project's repositories. */
export interface ProjectApp {
  id: string
  name: string
  platform: Platform
  bundle_id: string
}

export interface ProjectRepository {
  id: string
  project_id: string
  tracker: Tracker
  repository: string
  is_default: boolean
  created_at: string
}

export interface AppKey {
  id: string
  prefix: string
  revoked_at: string | null
  created_at: string
}

export interface AppKeyCreated extends AppKey {
  secret: string
}

export interface Target {
  project_id: string
  project_repository_id: string
  repository: string
  tracker: Tracker
  connection_id: string | null
  account_login?: string
  error?: string
}

export const ALL_TRACKERS: Tracker[] = ['github', 'gitlab', 'bitbucket']

export interface RepositoryLink {
  id: string
  project_id: string
  tracker: Tracker
  repository: string
  is_default: boolean
  created_at: string
}

export interface TrackerRepository {
  full_name: string
  private: boolean
  url: string
}

export const SEVERITIES = ['low', 'medium', 'high', 'critical'] as const
export const CATEGORIES = ['bug', 'crash', 'ui', 'other'] as const

export interface RoutingRule {
  id: string
  project_id: string
  position: number
  app_id: string | null
  severity: string | null
  category: string | null
  repository_id: string
  labels: string[]
  assignees: string[]
  milestone: string | null
}

export interface CrashProviderConnection {
  provider: 'sentry' | 'crashlytics'
  sentry?: { base_url: string; organization: string; project: string }
  has_credentials: boolean
}

export interface CrashlyticsStatus {
  connected: boolean
  google_email?: string
  apps?: string[]
}

/** A Firebase app the connected Google account can read. */
export interface FirebaseApp {
  /** `projects/<number>/apps/<app id>`, the form the apps endpoint takes. */
  name: string
  display_name: string
  platform: 'ANDROID' | 'IOS' | 'WEB' | string
  /** Android package or iOS bundle ID. */
  namespace: string
  /** Firebase project display name. */
  project: string
}

/** `queued`: not delivered yet, the worker may still pick it up.
 * `failed`: the worker gave up; `delivery_error` says why. */
export type ReportStatus = 'delivered' | 'queued' | 'failed'

/** One row of GET /apps/{id}/reports. */
export interface ReportSummary {
  report_id: string
  installation_id: string
  session_id: string
  trigger: string
  occurred_at: string
  status: ReportStatus
  delivery_error?: string
  issue_urls: string[]
}

export interface ReportPage {
  reports: ReportSummary[]
  next_cursor?: string
}

export interface ReportDelivery {
  project_repository_id: string
  url: string
  created_at: string
}

export interface ReportDetail {
  id: string
  app_id: string
  report_id: string
  installation_id: string
  session_id: string
  trigger: string
  occurred_at: string
  received_at: string
  processed_at?: string
  status: ReportStatus
  delivery_error?: string
  /** The report as the SDK sent it. */
  payload: unknown
  deliveries: ReportDelivery[]
}
