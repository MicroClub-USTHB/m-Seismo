-- migrate:up

-- Set when the report reopened its issue: the bug was closed and came back
-- in a newer build (FR-57). Alerts on regressions (FR-64) read it.
alter table report_deliveries add column regression boolean not null default false;

-- migrate:down

alter table report_deliveries drop column regression;
