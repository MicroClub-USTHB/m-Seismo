# GitHub integration

This page explains how m-Seismo reaches GitHub repositories on behalf of an
app. GitLab and Bitbucket, which use per-app OAuth tokens instead, are
covered in [gitlab-bitbucket.md](gitlab-bitbucket.md). It covers why m-Seismo uses a GitHub App, who a connection belongs to,
how the connect flow works and is secured, how tokens are handled, and how
issues are opened. All the code is in
`internal/provider/github/`, which is the only package that imports
`google/go-github` and `bradleyfalzon/ghinstallation`.

- [Why a GitHub App](#why-a-github-app)
- [Who a connection belongs to](#who-a-connection-belongs-to)
- [Credentials and token types](#credentials-and-token-types)
- [The connect flow](#the-connect-flow)
- [Why the callback needs the OAuth code](#why-the-callback-needs-the-oauth-code)
- [Listing and verifying repositories](#listing-and-verifying-repositories)
- [Opening issues](#opening-issues)
- [Rate limits](#rate-limits)
- [Configuration](#configuration)
- [Creating the GitHub App](#creating-the-github-app)
- [Failure modes](#failure-modes)
- [Not done yet](#not-done-yet)

---

## Why a GitHub App

PRD §3.4 says m-Seismo gets "the smallest set of permissions it needs: write
issues, read metadata". The two options compare like this:

| | GitHub App (chosen) | OAuth App |
|---|---|---|
| Scope | per repository, fine-grained: Issues R/W + Metadata R | `repo`: full read/write to every private repository of the user |
| Who chooses the repositories | the installer picks "all" or specific repositories | everything the user can access |
| Stored secret | none per owner; tokens are minted from the App key | a long-lived user token per owner, which must be encrypted at rest |
| Issue author | the App bot (`m-seismo[bot]`) | the owner's personal account |
| Survives the owner leaving the org | yes, the installation belongs to the org | no |

---

## Who a connection belongs to

A connection belongs to an **app**, not to the owner. The chain is:

```
owner ─< app ─< provider_connection (tracker=github, external_id=<installation id>, account_login)
          │
          └─< app_projects >─ project ─< project_repository (tracker=github, repository=owner/name)
```

- **The GitHub side.** The m-Seismo GitHub App is *installed* on a GitHub
  user or organisation. An installation reaches only that account's
  repositories, and only those the installer selected. It is identified by
  its **installation ID**.
- **The m-Seismo side.** A `provider_connections` row says "this app may use
  installation N", together with the account login it is on. The row is
  created by the connect flow started for that app, or copied from another of
  the owner's apps with *attach*.
- **Projects have no credentials.** A project repository only names a
  repository: `github` plus `octo-org/app`.
- **Sending.** When an app reports, the issue service looks at each linked
  project's default repository. It takes the first of the **app's** active
  GitHub connections whose `account_login` is the repository's owner
  (`Provider.Covers`) and opens the issue through that installation. If none
  matches, that target fails with "no github connection on this app covers
  octo-org/app", and the other targets go ahead.

**Several apps, one installation.** A GitHub App is installed at most once per
GitHub account, so two m-Seismo apps of the same owner that report into
`octo-org` use the same installation. Each has its own connection row, which
it can drop without affecting the other. They also share the same bot token
and the same GitHub rate limits, because GitHub counts those per
installation. With GitHub, separating apps is therefore about authorisation
and configuration inside m-Seismo, not about separate secrets. GitLab and
Bitbucket use per-app OAuth tokens and so have truly separate credentials
per app (see [gitlab-bitbucket.md](gitlab-bitbucket.md)).

**Never across owners.** An installation can belong to only one owner. The
database enforces this with the exclusion constraint
`provider_connections_one_owner_per_account`. If a second owner completes the
flow for an installation another owner already holds, they get "this github
account is already connected by another owner", even when their GitHub user
genuinely has access to it.

**Who opens the issues.** API calls use an installation token minted from the
App's private key, so issues and comments appear as `m-seismo[bot]`. The
OAuth step during installation only proves *who installed* the App (see
[Why the callback needs the OAuth code](#why-the-callback-needs-the-oauth-code)).
Its user token is thrown away straight after.

---

## Credentials and token types

| Credential | Where it comes from | Lifetime | Used for |
|---|---|---|---|
| **App private key** (PEM) | GitHub App settings, stored in config | until rotated | signing App JWTs |
| **App JWT** | signed by `ghinstallation.AppsTransport` | ~10 min | calling `/app/...` endpoints, e.g. minting installation tokens |
| **Installation token** | `POST /app/installations/{id}/access_tokens` (done by `ghinstallation.Transport`) | 1 h, refreshed automatically | every repository and issue call |
| **Client ID / secret** | GitHub App settings | until rotated | exchanging the OAuth `code` at install time |
| **User-to-server token** | `POST /login/oauth/access_token` | **used once, then dropped** | proving the installing user can access the installation |

m-Seismo stores **no GitHub secret per owner or per app**. A
`provider_connections` row holds only the installation ID and display data.

`Provider.installation(externalID)` keeps one `*github.Client` per
installation ID in a mutex-guarded map, shared by every app that uses that
installation. Each client wraps a
`ghinstallation.Transport` built with `NewFromAppsTransport`. The transport
caches the installation token and refreshes it shortly before it expires, so
repeated calls don't mint new tokens.

---

## The connect flow

The flow is started **for one app**. The Callback URL is the same for every
app, because a GitHub App has exactly one. The app travels in the one-time
state.

```mermaid
sequenceDiagram
    autonumber
    participant UI as Admin console
    participant API as m-Seismo API
    participant R as Redis
    participant B as Owner's browser
    participant GH as github.com
    participant GAPI as api.github.com

    UI->>API: GET /api/v1/apps/{appID}/connect/github (Bearer JWT)
    API->>API: GetApp(appID, owner) — 404 if not the owner's
    API->>R: SET provider_state:<random 32B> = "github:<ownerID>:<appID>" EX 600
    API-->>UI: {"url": "https://github.com/apps/<slug>/installations/new?state=<s>"}
    UI->>B: navigate to url
    B->>GH: install App, pick account and repositories, authorise
    GH-->>B: 302 to Callback URL ?installation_id=42&setup_action=install&code=<c>&state=<s>
    B->>API: GET /api/v1/providers/github/callback?...
    API->>R: GETDEL provider_state:<s> → "github:<ownerID>:<appID>"
    API->>GH: POST /login/oauth/access_token (client_id, client_secret, code)
    GH-->>API: {"access_token": "<user token>"}
    API->>GAPI: GET /user/installations (as the user)
    GAPI-->>API: [{id: 42, account: {login: "octo-org", type: "Organization"}}, …]
    API->>API: 42 in the list? yes → Account{42, octo-org, Organization}
    API->>API: UpsertProviderConnection(owner, app, github, "42", …)
    API-->>B: 302 {frontend_url}/apps/{appID}/connections?status=connected&provider=github&connection_id=<uuid>
```

What happens at each step, and where in the code:

1. **`app.Handler.connect`** calls `provider.Service.StartConnect(owner, app,
   tracker)`:
   - It checks that the app belongs to the owner (404 otherwise).
   - It generates 32 random bytes, encoded as base64url: that is the state.
   - It stores `"<tracker>:<ownerID>:<appID>"` in Redis under
     `provider_state:<state>`, with a **10-minute TTL**.
   - It returns `Provider.InstallURL(state)`.
2. The API returns the URL as **JSON**, not a redirect. A single-page app
   sending a bearer token can't follow a cross-origin redirect usefully, so it
   navigates the window to the URL itself.
3. GitHub sends the browser to the App's **Callback URL** with the query
   parameters. The browser carries no bearer token, so this route is public.
4. **`provider.Service.FinishConnect`**:
   - takes the state with `GETDEL`, which makes it **single-use**: a replayed
     callback fails with "unknown or expired state";
   - checks that the state has all three parts and that its tracker matches
     the path tracker;
   - recovers the owner and the app from the state, not from the request;
   - calls `Provider.CompleteInstall` to verify the installation (next
     section);
   - upserts the connection for that app. The same installation on the same
     app updates the existing row. If another owner already holds the
     installation, the result is 409 "this github account is already
     connected by another owner".
5. **`provider.Handler.callback`** always redirects:
   - to `{server.frontend_url}/apps/{appID}/connections` with
     `status=connected&provider=github&connection_id=…`, or with
     `status=error&provider=github&reason=<client-safe message>` when the
     state was valid but something later failed;
   - to `{server.frontend_url}/apps` with `status=error` when the state was
     missing, unknown or malformed, because the app is unknown then.

   Internal errors are logged, and the reason is always "internal error".

Re-installing, or changing which repositories the installation covers, runs
the same flow. The upsert refreshes the login and type and clears
`suspended_at`. The connection ID stays the same.

### Sharing an installation: attach

Running the install flow again for an App that is already installed on an
account only shows GitHub's settings page. To give a second app the same
installation, the owner **attaches** an existing connection:

```http
POST /api/v1/apps/{appB}/connections
{"connection_id": "<a connection of app A>"}
```

`provider.Service.AttachConnection` loads app B and the source connection as
the same owner, refuses a suspended source, and upserts a copy for app B.
There is no OAuth round trip, because the owner already proved access when
the source connection was made. `GET /api/v1/providers/connections` lists
every connection of every app of the owner, to choose from.

---

## Why the callback needs the OAuth code

The callback's `installation_id` is just a query parameter, and anyone can
edit it. If m-Seismo saved it as is, an attacker could:

1. start the connect flow on their own m-Seismo account, getting a valid
   state;
2. replace `installation_id` in the callback with **a victim's**
   installation ID (these IDs are sequential and easy to guess);
3. get a connection to the victim's installation, then open issues and list
   repositories through it.

`github.Provider.CompleteInstall` prevents this:

- It requires `code`, which GitHub only sends when the App has **"Request
  user authorization (OAuth) during installation"** turned on. Without it the
  callback fails with a message saying to turn that option on.
- It exchanges the code for a user-to-server token (`exchangeCode`).
- It pages through `GET /user/installations` *as that user*. This lists the
  installations of **this App** that the user can access.
- It accepts only if `installation_id` is in that list. Otherwise it returns
  422 "the authorizing GitHub user cannot access this installation".

The account login and type come from that same trusted response. The user
token is then discarded.

Other cases `CompleteInstall` handles:

| Callback query | Result |
|---|---|
| `setup_action=request` | 422. An org member *requested* the install and an org owner must approve it. There is no installation yet. |
| missing or non-numeric `installation_id` | 422 |
| missing `code` | 422, with a hint to turn on user authorization |
| GitHub rejects the code (expired, reused, wrong client secret) | 422 "github rejected the authorization code: <error>" |

This is tested in `github_test.go`, in `TestCompleteInstall` under "forged
installation id".

---

## Listing and verifying repositories

- **`ListRepositories(c)`** calls `GET /installation/repositories`
  (`Apps.ListRepos`) as the installation, 100 per page, following
  `NextPage`. It returns `{full_name, private, url}` for each repository.
  Exposed at `GET /api/v1/apps/{appID}/connections/{id}/repositories`.
- **`HasRepository(c, "owner/name")`** calls `GET /repos/{owner}/{name}` as
  the installation. A 404 means the installation can't see the repository
  (not selected, or doesn't exist) and returns `false`. Other errors are
  returned as errors. Nothing calls it on the request path any more. It is
  kept for a future "check this app's targets against GitHub" action.
- **`ValidateRepository("owner/name")`** checks the format only.
  `project.Service.LinkRepository` calls it, so linking a repository to a
  project needs no credentials and no GitHub call.
- **`Covers(c, "owner/name")`** is true when `owner` equals the connection's
  `account_login`, ignoring case, because an installation only ever reaches
  its own account's repositories. The issue service uses it to choose the
  app's connection for each target, without calling GitHub. A repository
  that matches but wasn't selected for the installation fails when the issue
  is opened (GitHub answers 404), and `GET /apps/{id}/targets` shows it as
  covered.

Repository names must be `owner/name`. `splitRepository` rejects anything
else with 422.

---

## Opening issues

`Provider.Opener(c)` returns an `opener` bound to the installation client for
`c.ExternalID`. It implements `issue.Opener`:

| Method | GitHub call | Notes |
|---|---|---|
| `Open(Issue)` | `POST /repos/{o}/{r}/issues` | Sends title, body (omitted if empty), labels, assignees, and milestone (see below). Returns `Ref{ID: "o/r#N", URL: html_url}`. |
| `Comment(Ref, body)` | `POST /repos/{o}/{r}/issues/{N}/comments` | For dedup (FR-55). |
| `IsOpen(Ref)` | `GET /repos/{o}/{r}/issues/{N}` | `state == "open"`. For status sync (FR-51) and regressions (FR-57). |
| `Reopen(Ref, labels)` | `PATCH /repos/{o}/{r}/issues/{N}` then `POST /repos/{o}/{r}/issues/{N}/labels` | `state: open`, `state_reason: reopened`; the labels are added to the issue's, not replacing them. For regressions (FR-57). |

**Ref format.** `Ref.ID` is `owner/name#number`, so `Comment`, `IsOpen` and
`Reopen` work with the ref alone, without a database lookup. `parseRef` validates it.

**Milestones.** `issue.Issue.Milestone` is a *title*, which is what a routing
rule would hold. GitHub wants a *number*. `milestoneNumber` pages through the
open milestones and matches the title exactly. If none matches, the issue is
opened **without** a milestone and a warning is logged. A typo in a routing
rule should not block the bug report.

**Labels and assignees.** These are passed through unchanged. m-Seismo does
not check them first, so GitHub decides how to handle unknown labels or
users who can't be assigned. If GitHub rejects the request, that error
becomes the target's `Result.Err` in `issue.Service`.

---

## Rate limits

GitHub enforces two kinds of limit. m-Seismo is built to stay under them,
and to behave predictably when it doesn't.

| Limit | What GitHub does | Error go-github returns |
|---|---|---|
| **Primary**: about 5,000 REST requests per hour **per installation** (more for large orgs) | `403`/`429` with `X-RateLimit-Remaining: 0` and `X-RateLimit-Reset` | `*github.RateLimitError`. Until the reset, go-github also refuses further calls on that client without contacting GitHub. |
| **Secondary**: bursts, concurrency, and especially **content creation** (opening issues and comments: about 80/min, 500/h). GitHub asks for writes one at a time, at least 1 s apart. | `403`/`429` with a `secondary-rate-limits` documentation URL, usually with `Retry-After` | `*github.AbuseRateLimitError` (`RetryAfter`) |

### What m-Seismo does about them

All of this lives in `internal/provider/github/ratelimit.go`.

1. **Write pacing.** Each installation has a `pacer`. Writes (create issue,
   comment) reserve consecutive slots at least `github.min_write_interval`
   apart (default **1 s**). Concurrent reports to the same installation are
   therefore serialised, not bunched. Reads are not paced.
2. **Retry only what GitHub refused.** A rate-limited request was not
   processed, so retrying it can't create a duplicate. `call()` waits for
   `Retry-After` (secondary), or until `X-RateLimit-Reset` + 1 s (primary),
   and retries, up to 3 attempts. It only waits if the wait is ≤
   `github.max_rate_limit_wait` (default **30 s**) **and** fits within the
   request context's deadline. Otherwise it gives up at once.
3. **Typed, retryable failure.** Giving up returns `*issue.RateLimitError`
   (`Tracker`, `Wait`, `Secondary`, the wrapped cause). It implements
   `RetryAfter()`, so:
   - `issue.Service` **skips every other target on the same connection**,
     because the limit is per installation, and gives each the same error.
     Targets on other connections are still tried.
   - The HTTP layer maps it to **`429` with `Retry-After`**.
   - The future retry queue (FR-62) can reschedule after `Wait`.
4. **Other errors are not retried**, including 5xx. A POST that failed for
   an unknown reason may still have created the issue, and retrying could
   open a duplicate. Those failures go to the caller as they are.
5. **Fewer calls.** Open milestones are cached per repository for 5 minutes,
   so an issue with a milestone usually costs one request. Installation
   tokens are cached and refreshed by ghinstallation. There is one client per
   installation, so go-github's per-client rate tracking is per installation
   too.
6. **Early warning.** `quotaWatcher` reads `X-RateLimit-*` on every response
   and logs `github installation is low on API quota` once per reset window,
   when less than 10% of the quota is left.
7. **m-Seismo's own throttle.** `POST /apps/{id}/test-issue` is limited to
   `limits.test_issues_per_minute` per app (default **10**, counted in
   Redis), so a stuck button or a script can't use up an installation's
   quota.

Example log lines:

```
WARN github rate limit: waiting before retry installation=18579503 secondary=true wait=1s attempt=1
WARN github installation is low on API quota installation=14974346 resource=core remaining=0 limit=5000 reset=2026-10-19T12:09:25Z
WARN github rate limit: giving up installation=14974346 secondary=false retry_after=1h0m0.7s attempt=1
```

### What callers see

| Situation | `issue.Service` result | `POST /apps/{id}/test-issue` |
|---|---|---|
| Secondary limit, `Retry-After` fits | success after waiting | `201`, slower |
| Limit, wait too long / past deadline | `Result.Err` wraps `*issue.RateLimitError` | `429` + `Retry-After`, per-target `retry_after_seconds` |
| Primary quota exhausted | same, `Wait` ≈ time to reset; later calls fail without contacting GitHub | `429` until the reset |
| Too many test issues for the app | — | `429 too many test issues for this app; retry later` + `Retry-After` |

`internal/provider/github` tests both limits against an `httptest` server.
`scripts/api/issues.sh` checks every row of this table in fake mode only, so
those checks are skipped against a real GitHub App.

## Configuration

| Key (env var) | Required | Notes |
|---|---|---|
| `github.app_id` (`SEISMO_GITHUB_APP_ID`) | to turn GitHub on | `0` or unset → provider disabled, with a warning in the log |
| `github.app_slug` (`SEISMO_GITHUB_APP_SLUG`) | yes | the `<slug>` in `https://github.com/apps/<slug>` |
| `github.client_id` / `github.client_secret` | yes | for the OAuth code exchange |
| `github.private_key` (`SEISMO_GITHUB_PRIVATE_KEY`) | one of the two | PEM contents. A value with literal `\n` sequences and no real newlines is un-escaped, which is common with env vars. |
| `github.private_key_path` | one of the two | read when `private_key` is empty |
| `github.api_url` | no | default `https://api.github.com/`; change for GitHub Enterprise (`https://ghe.example.com/api/v3/`) or tests |
| `github.web_url` | no | default `https://github.com/`; used for the install URL and OAuth exchange |
| `github.min_write_interval` (`SEISMO_GITHUB_MIN_WRITE_INTERVAL`) | no | default `1s`; spacing between write requests per installation |
| `github.max_rate_limit_wait` (`SEISMO_GITHUB_MAX_RATE_LIMIT_WAIT`) | no | default `30s`; longest single wait for a rate limit before failing with a retryable error. A negative value never waits. |
| `github.webhook_secret` (`SEISMO_GITHUB_WEBHOOK_SECRET`) | for webhooks | the App's webhook secret. Empty → `POST /api/v1/webhooks/github` answers 404. |
| `limits.test_issues_per_minute` (`SEISMO_LIMITS_TEST_ISSUES_PER_MINUTE`) | no | default `10`; per-app throttle on `POST /apps/{id}/test-issue`. `0` turns it off. |
| `server.public_url` | for setup | the base of the Callback URL you enter in GitHub; not used in code yet |
| `server.frontend_url` | yes | where the callback redirects the browser |

`github.FromConfig` fails startup when the App ID is set but the slug,
client ID, client secret or private key is missing or invalid. The provider
is then configured but broken, and a startup failure makes that obvious.

---

## Creating the GitHub App

1. Go to GitHub → Settings (yours or the org's) → Developer settings →
   GitHub Apps → **New GitHub App**.
2. **Homepage URL**: anything, e.g. the repository URL.
3. **Callback URL** (under *Identifying and authorizing users*):
   `{SEISMO_SERVER_PUBLIC_URL}/api/v1/providers/github/callback`.
4. Tick **Request user authorization (OAuth) during installation**.
   **Required.** GitHub then greys out the **Setup URL** and sends the
   browser to the Callback URL after the installation, with
   `installation_id`, `setup_action`, `code` and `state`.
5. **Webhook**: tick *Active*. **Webhook URL**:
   `{SEISMO_SERVER_PUBLIC_URL}/api/v1/webhooks/github`. **Webhook secret**:
   a long random string (`openssl rand -hex 32`), also set as
   `SEISMO_GITHUB_WEBHOOK_SECRET`. GitHub must reach the URL: in local
   development, relay it with [smee.io](https://smee.io) or a tunnel.
6. **Repository permissions**: Issues → *Read and write*, Metadata →
   *Read-only*. Leave everything else at *No access*. Under **Subscribe to
   events**, tick **Issues**.
7. **Where can this GitHub App be installed?** Choose *Any account* if
   owners will install it on organisations other than yours.
8. Create the App, then:
   - copy the **App ID** and **Client ID**;
   - **Generate a new client secret** and copy it;
   - **Generate a private key**, which downloads a `.pem` file;
   - take the **slug** from the App's public page URL.
9. Fill `SEISMO_GITHUB_*` in `backend/.env` and restart. `GET /api/v1/providers`
   should now return `{"providers":["github"]}`.

---

## Failure modes

| Situation | What the owner sees |
|---|---|
| State expired (more than 10 minutes on GitHub) or reused | redirect with `status=error&reason=unknown or expired state` |
| Org install awaiting approval | `reason=installation requested; an organization owner must approve it first` |
| User authorization not enabled on the App | `reason=missing authorization code: enable …` |
| Installation already held by another owner | `reason=this github account is already connected by another owner` |
| The app has no connection on the repository's account | target error `no github connection on this app covers octo-org/x`; `GET /apps/{id}/targets` shows it before anything is sent |
| The installation doesn't include the repository | target error with GitHub's 404 when the issue is opened |
| App uninstalled on GitHub, connection still in m-Seismo | Repository and issue calls fail. `issue.Service` reports the error for that target; HTTP calls return 500 and log the GitHub 404. Disconnect and reconnect to fix it. |
| GitHub down | that target's `Result.Err` is set; the other targets go ahead |
| GitHub rate limit | waited out when short; otherwise `429` / `*issue.RateLimitError`, see [Rate limits](#rate-limits) |

---

## Webhook: issue closed or reopened

When an issue is closed or reopened on GitHub, in any repository the App is
installed on, GitHub sends an `issues` event to
`POST /api/v1/webhooks/github`. m-Seismo records the new state of its own
issue (`issues.state`): a closed issue means the bug of the reports under it
is fixed, and a crash with the same fingerprint coming in later opens a new
issue instead of a comment.

```
developer closes org/mobile#42 ─▶ GitHub ─▶ POST /api/v1/webhooks/github
                                             X-GitHub-Event: issues
                                             X-Hub-Signature-256: sha256=…
                                             {"action":"closed", "issue":{"number":42},
                                              "repository":{"full_name":"org/mobile"}}
                                                   │
                                   signature ok? ──┴─ no → 401
                                                   │
                                   issues.external_id = "org/mobile#42" (any case)
                                   state open → closed                  → 204
```

- **Signature.** Every delivery carries `X-Hub-Signature-256`, the
  HMAC-SHA256 of the body with the webhook secret. It is checked in constant
  time; a delivery without a valid one gets 401 and changes nothing.
- **What is used.** `issues` events with action `closed` (→ `closed`) or
  `reopened` (→ `open`). Every other event or action, `ping` included, gets
  204 and is ignored. An issue m-Seismo didn't open is ignored too.
- **Repeats.** Recording a state the issue already has changes nothing, so a
  delivery GitHub sends twice is harmless.
- **Failures.** A database error answers 500: GitHub lists the delivery as
  failed and it can be redelivered from the App's *Advanced* settings.
- **Order.** Deliveries are applied as they come. A close and a reopen sent
  within the same moment and delivered out of order would leave the older
  state.

---

## Not done yet

- **Webhooks** (`installation.deleted`, `installation.suspend`,
  `installation_repositories`). These are needed to set `suspended_at` and
  clean up automatically. The column and the filters already exist.
- **Uninstall on disconnect.** `DELETE /apps/{id}/connections/{connectionID}`
  only removes that app's connection; other apps sharing the installation
  keep theirs. The owner removes the App on GitHub themselves.
- **Retries / outbox.** A target that fails with a rate-limit error that is
  too long to wait for, or with any other error, is not retried later yet
  (FR-62). `*issue.RateLimitError.Wait` gives the delay. The NATS JetStream
  connection is already wired in `infra` for this.
