-- migrate:up
-- Debug files of an app's builds, used to turn a crash trace back into file
-- names and line numbers: an R8/ProGuard mapping file for Android, a dSYM
-- for iOS. One per build. data is the upload, gzipped.
CREATE TABLE app_symbol_files (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    app_id uuid NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('proguard', 'dsym')),
    version text NOT NULL,
    build text NOT NULL DEFAULT '',
    name text NOT NULL,
    size bigint NOT NULL,
    data bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (app_id, kind, version, build)
);

-- migrate:down
DROP TABLE IF EXISTS app_symbol_files;
