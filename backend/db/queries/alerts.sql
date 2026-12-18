-- name: CreateAlertDestination :one
INSERT INTO alert_destinations (id, project_id, kind, name, url_ciphertext, url_host, events, spike_threshold, spike_window_minutes, enabled)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: LockProjectAlertDestinations :one
-- Makes the requests that add a destination to one project wait for each
-- other, so the count they check is still true when they insert. Run it in
-- the transaction of the insert. NO KEY UPDATE leaves the rest of the
-- project's writes alone, the reports of its apps included.
SELECT id FROM projects
WHERE id = $1
FOR NO KEY UPDATE;

-- name: ListAlertDestinations :many
SELECT * FROM alert_destinations
WHERE project_id = $1
ORDER BY created_at, id;

-- name: GetAlertDestination :one
SELECT * FROM alert_destinations
WHERE id = $1 AND project_id = $2;

-- name: UpdateAlertDestination :one
UPDATE alert_destinations
SET kind = $3,
    name = $4,
    url_ciphertext = $5,
    url_host = $6,
    events = $7,
    spike_threshold = $8,
    spike_window_minutes = $9,
    enabled = $10,
    updated_at = now()
WHERE id = $1 AND project_id = $2
RETURNING *;

-- name: DeleteAlertDestination :execrows
DELETE FROM alert_destinations
WHERE id = $1 AND project_id = $2;

-- name: ListAlertTargetsForIssue :many
-- The enabled destinations of the issue's project that want this event,
-- with what an alert says about the issue.
SELECT sqlc.embed(ad),
    i.title AS issue_title,
    i.url AS issue_url,
    pr.repository,
    p.name AS project_name,
    coalesce(a.name, '')::text AS app_name
FROM issues i
JOIN project_repositories pr ON pr.id = i.project_repository_id
JOIN projects p ON p.id = pr.project_id
JOIN alert_destinations ad ON ad.project_id = p.id
LEFT JOIN apps a ON a.id = i.app_id
WHERE i.id = sqlc.arg(issue_id)
  AND ad.enabled
  AND sqlc.arg(event)::text = ANY (ad.events)
ORDER BY ad.created_at, ad.id;

-- name: CountIssueReportsSince :one
-- How many reports of the issue the server received in the last minutes.
SELECT count(*)::int
FROM report_deliveries d
JOIN reports r ON r.id = d.report_id
WHERE d.issue_id = sqlc.arg(issue_id)::uuid
  AND r.received_at > now() - make_interval(mins => sqlc.arg(minutes)::int);

-- name: ClaimSpikeAlert :execrows
-- Records that the destination is told about a spike of the issue now.
-- Changes no row when it was already told within the last minutes, so
-- only one of several workers sends the alert.
INSERT INTO alert_spikes (alert_destination_id, issue_id)
VALUES (sqlc.arg(alert_destination_id), sqlc.arg(issue_id))
ON CONFLICT (alert_destination_id, issue_id) DO UPDATE
SET alerted_at = now()
WHERE alert_spikes.alerted_at <= now() - make_interval(mins => sqlc.arg(minutes)::int);
