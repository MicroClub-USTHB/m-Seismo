# Alerts to Slack, Teams or any web address

A project can tell a chat channel, or any web address, when something
happens to its issues (FR-64, FR-65):

| Event | When |
|---|---|
| `new_issue` | a report opened a new issue in one of the project's repositories |
| `spike` | one issue got more than N reports within a period |
| `regression` | a closed bug came back. **Not sent yet**, see [Regressions](#regressions) |

## Destinations

A destination is one address alerts are posted to. A project can have up to
10. The routes are in the [Bruno collection](../bruno) under "13 Alerts".

```sh
curl -X POST "$BASE/api/v1/projects/$PROJECT_ID/alerts" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"kind":"slack","name":"#mobile-bugs","url":"https://hooks.slack.com/services/T000/B000/XXXX"}'
```

| Field | Default | Meaning |
|---|---|---|
| `kind` | required | `slack`, `teams` or `webhook`: the format of the message |
| `url` | required | where to post it |
| `name` | the host of `url` | a label for the dashboard, up to 100 characters |
| `events` | all three | which events this destination wants |
| `spike_threshold` | `10` | a spike is **more than** this many reports of one issue… |
| `spike_window_minutes` | `60` | …within this many minutes (1 to 10080, one week) |
| `enabled` | `true` | `false` keeps the destination but sends it nothing |

| Route | Does |
|---|---|
| `GET /projects/{id}/alerts` | list the project's destinations |
| `POST /projects/{id}/alerts` | add one |
| `PATCH /projects/{id}/alerts/{alertID}` | change the fields sent, leave the others |
| `DELETE /projects/{id}/alerts/{alertID}` | remove one |
| `POST /projects/{id}/alerts/{alertID}/test` | send a test alert now and wait for the answer: 204 when the destination accepted it, 502 with the reason when it did not, 429 after 10 tests in a minute |

### The address is a secret

A Slack or Teams webhook address lets anyone who has it post to the
channel. So the address is:

- stored encrypted (AES-256-GCM with `secrets.encryption_key`, bound to the
  destination's ID, like the OAuth tokens in `connection_secrets`);
- never returned by the API. A destination shows `url_host` only, for
  example `hooks.slack.com`. To change the address, send a new `url`;
- never logged. Delivery errors name the destination's ID and leave the
  address out.

### Where alerts may go

Owners type these addresses and the backend then calls them, so the backend
must not be made to call its own network:

- the address must start with `https://` and have no user name or password;
- the connection is refused when the host is, or resolves to, a loopback,
  private, link-local or other non-public address. That covers the cloud
  metadata address `169.254.169.254`. The check is made on the address being
  connected to, after DNS, so a public name that points inside is refused
  too;
- redirects are not followed;
- a request has 5 seconds, and only the first 4 KB of the answer are read;
- no proxy is used, also when `HTTPS_PROXY` is set, because the proxy would
  make the connection and the check above would no longer see the real
  address.

`alerts.allow_insecure_urls` (`SEISMO_ALERTS_ALLOW_INSECURE_URLS`, `false`
by default) also accepts `http://` and private or local addresses. It is
for development, and for a deployment whose chat server is on its own
network and whose owners are trusted.

## Messages

**Slack** (`kind: slack`), the body of an incoming webhook:

```json
{"text": "*Spike: 12 reports in 1 hour*\nShop · Shop iOS · octo-org/shop\n<https://github.com/octo-org/shop/issues/7|Crash in checkout>"}
```

**Teams** (`kind: teams`), an Adaptive Card for a Workflows webhook (a
workflow with the "When a Teams webhook request is received" trigger).
Microsoft retired the older Office 365 connector webhooks; this is the
format Microsoft documents for their replacement.

```json
{
  "type": "message",
  "attachments": [{
    "contentType": "application/vnd.microsoft.card.adaptive",
    "contentUrl": null,
    "content": {
      "$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
      "type": "AdaptiveCard",
      "version": "1.2",
      "body": [
        {"type": "TextBlock", "text": "New issue", "weight": "Bolder", "size": "Medium", "wrap": true},
        {"type": "TextBlock", "text": "Shop · Shop iOS · octo-org/shop", "isSubtle": true, "wrap": true},
        {"type": "TextBlock", "text": "Crash in checkout", "wrap": true}
      ],
      "actions": [{"type": "Action.OpenUrl", "title": "Open the issue", "url": "https://github.com/octo-org/shop/issues/7"}]
    }
  }]
}
```

**Any web address** (`kind: webhook`), a JSON `POST`:

```json
{
  "event": "spike",
  "test": false,
  "text": "Spike: 12 reports in 1 hour",
  "project": {"id": "…", "name": "Shop"},
  "app": "Shop iOS",
  "issue": {"id": "…", "title": "Crash in checkout", "url": "https://github.com/octo-org/shop/issues/7", "repository": "octo-org/shop"},
  "spike": {"reports": 12, "threshold": 10, "window_minutes": 60},
  "sent_at": "2026-12-11T10:00:00Z"
}
```

`spike` is only there for a spike. `test` is `true` for the test action.
Any 2xx answer counts as delivered. The request is not signed: put a token
in the address if the receiver needs to know the request is from m-Seismo.

## When they are sent

The worker tells the alert service after it recorded where a report went
(see [worker.md](worker.md)):

- the report opened an issue: `new_issue`;
- the report was added to an open issue as a comment: the alert service
  counts the issue's reports and may send `spike`.

A report the queue delivers twice alerts once, because a recorded delivery
is skipped. The test issue action (`POST /apps/{id}/test-issue`) does not go
through the worker and sends no alert.

Only crashes are grouped into one issue (see
[worker.md](worker.md#one-issue-per-bug)). A report without a crash always
opens its own issue, so it sends `new_issue` every time and can never be
part of a spike.

Alerts are sent in the background, best effort. They never slow down or
fail the processing of a report. A destination that is down or answers with
an error is logged (`alert not sent`) and not tried again.

### Spikes

For each destination that wants `spike`, after a report was added to an
issue:

1. Count the reports of that issue the server received in the last
   `spike_window_minutes`.
2. If that is more than `spike_threshold`, record in `alert_spikes` that
   this destination was told about this issue now, unless it was told
   within the last `spike_window_minutes`.
3. Send the alert only when step 2 recorded something.

Step 2 is one SQL statement, so when several workers pass the threshold at
the same moment, one of them sends the alert. One spike is one alert, not
one per report after the threshold. A spike that is still going on when the
window has passed sends another alert, at most one per window.

The threshold and the period belong to the destination, so one project can
tell a busy channel at 50 reports in an hour and an on-call address at 500.

### Regressions

`alert.Service.Regression(ctx, issueID)` sends the `regression` event to the
destinations that want it. It is tested, but nothing calls it yet: on this
branch a closed bug that comes back just opens a new issue, which sends
`new_issue`. Regression detection (#85) should call it where it reopens an
issue, in place of the `Occurrence` call the worker makes for a grouped
report (`Processor.alert` in `internal/worker/process.go`).

## Data

`alert_destinations`, one row per destination:

| Column | Meaning |
|---|---|
| `project_id` | the project; cascade on delete |
| `kind` | `slack`, `teams` or `webhook` |
| `name` | label |
| `url_ciphertext` | the address, encrypted |
| `url_host` | the host of the address, shown by the API |
| `events` | subset of `new_issue`, `regression`, `spike` |
| `spike_threshold`, `spike_window_minutes` | the spike rule |
| `enabled` | off keeps the row and sends nothing |

`alert_spikes`, one row per destination and issue that had a spike alert:
`alerted_at` is when the last one was sent. Rows go away with the
destination or the issue.

## Limits

- No retry and no delivery history: a failed alert is only in the logs.
- No digest or quiet hours: a burst of new bugs is a burst of messages.
  Slack limits an incoming webhook to about one message per second and
  answers 429 above that; those alerts are lost.
- Sending is one goroutine per event, not a queue. An alert being sent when
  the process is killed is lost. A clean stop waits for the ones in flight.
- The generic webhook is not signed (see above).
- A deployment that can only reach the internet through a proxy can't send
  alerts.

## Tests

`go test ./internal/alert/`:

- the address rules, and delivery against a local HTTP server: refused
  loopback addresses by IP and by name, plain http, redirects, errors that
  leave the address out, a capped answer;
- the three message formats;
- `TestServiceOnPostgres`, on a real Postgres (testcontainers, see
  [testing.md](testing.md)): the routes, the encrypted address, owner
  isolation, new issue, the regression entry point, one alert per spike with
  concurrent callers, per-destination thresholds, cascades.

`go test ./internal/worker/` covers which calls the worker makes.
