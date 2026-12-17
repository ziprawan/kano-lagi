-- name: GetAppState :one
SELECT value
FROM app_state
WHERE key = $1;

-- name: SetAppState :exec
INSERT INTO app_state (key, value, updated_at)
VALUES ($1, $2, now())
ON CONFLICT (key) DO UPDATE
SET value = EXCLUDED.value,
    updated_at = now();

-- name: DeleteAppState :exec
DELETE FROM app_state
WHERE key = $1;
