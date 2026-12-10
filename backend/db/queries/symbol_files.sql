-- name: UpsertAppSymbolFile :one
-- Uploading again for the same build replaces the file. created_at moves
-- with it, so anything cached from the old one is told apart.
INSERT INTO app_symbol_files (app_id, kind, version, build, name, size, data)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (app_id, kind, version, build) DO UPDATE
SET name = EXCLUDED.name, size = EXCLUDED.size, data = EXCLUDED.data, created_at = now()
RETURNING id, app_id, kind, version, build, name, size, created_at;

-- name: ListAppSymbolFiles :many
SELECT id, app_id, kind, version, build, name, size, created_at
FROM app_symbol_files
WHERE app_id = $1
ORDER BY created_at DESC;

-- name: FindAppSymbolFile :one
-- The file for a build: the one uploaded for this exact build, else the one
-- uploaded for the version without a build.
SELECT id, created_at
FROM app_symbol_files
WHERE app_id = $1 AND kind = $2 AND version = $3 AND build IN (sqlc.arg(build)::text, '')
ORDER BY (build = sqlc.arg(build)::text) DESC
LIMIT 1;

-- name: GetAppSymbolFileData :one
SELECT data FROM app_symbol_files
WHERE id = $1;

-- name: DeleteAppSymbolFile :execrows
DELETE FROM app_symbol_files
WHERE id = $1 AND app_id = $2;
