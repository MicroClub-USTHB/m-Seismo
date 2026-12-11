-- migrate:up
-- Where a project sends its alerts: a Slack or Teams webhook, or any web
-- address. The address often carries a token, so it is stored encrypted
-- (AES-256-GCM, bound to id). url_host is the part the API may show.
create table alert_destinations (
    id uuid primary key default gen_random_uuid(),
    project_id uuid not null references projects (id) on delete cascade,
    kind text not null check (kind in ('slack', 'teams', 'webhook')),
    name text not null,
    url_ciphertext bytea not null,
    url_host text not null,
    events text[] not null default '{new_issue,regression,spike}'
        check (events <@ array['new_issue', 'regression', 'spike']),
    -- a spike is more than spike_threshold reports of one issue within
    -- spike_window_minutes
    spike_threshold integer not null default 10 check (spike_threshold >= 1),
    spike_window_minutes integer not null default 60 check (spike_window_minutes between 1 and 10080),
    enabled boolean not null default true,
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now()
);

create index alert_destinations_project_id_idx on alert_destinations (project_id);

-- When a destination was last told about a spike of an issue, so one spike
-- sends one alert and not one per report after the threshold.
create table alert_spikes (
    alert_destination_id uuid not null references alert_destinations (id) on delete cascade,
    issue_id uuid not null references issues (id) on delete cascade,
    alerted_at timestamptz not null default now(),
    primary key (alert_destination_id, issue_id)
);

-- migrate:down
drop table alert_spikes;
drop table alert_destinations;
