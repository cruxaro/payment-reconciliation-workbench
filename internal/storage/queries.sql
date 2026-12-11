-- name: ReadAuditHead :one
SELECT seq, head FROM audit_cursor WHERE singleton;

-- name: WorkspaceName :one
SELECT name FROM organization WHERE id = 1;

-- name: ReleaseSession :exec
DELETE FROM login_session WHERE token_hash = $1;
