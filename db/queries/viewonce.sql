-- name: GetVoRequestByMessage :one
SELECT *
FROM vo_requests
WHERE chat_jid = $1 AND message_id = $2;

-- name: GetVoRequestByApproval :one
SELECT *
FROM vo_requests
WHERE chat_jid = $1 AND approval_message_id = $2;

-- UpsertPendingVoRequest creates a new pending request or refreshes an existing
-- pending one. Already approved/denied/processing rows are never overwritten
-- (pgx.ErrNoRows is returned when the row is no longer pending).
-- name: UpsertPendingVoRequest :one
INSERT INTO vo_requests (
    chat_jid, message_id, requester_jid, message_owner_jid, approval_message_id,
    status, url, direct_path, media_key, file_sha256, file_enc_sha256,
    media_type, mimetype, caption, is_ptt, seconds, width, height
)
VALUES (
    @chat_jid, @message_id, @requester_jid, @message_owner_jid, @approval_message_id,
    'pending', @url, @direct_path, @media_key, @file_sha256, @file_enc_sha256,
    @media_type, @mimetype, @caption, @is_ptt, @seconds, @width, @height
)
ON CONFLICT (chat_jid, message_id) DO UPDATE
SET requester_jid = EXCLUDED.requester_jid,
    approval_message_id = EXCLUDED.approval_message_id,
    url = EXCLUDED.url,
    direct_path = EXCLUDED.direct_path,
    media_key = EXCLUDED.media_key,
    file_sha256 = EXCLUDED.file_sha256,
    file_enc_sha256 = EXCLUDED.file_enc_sha256,
    media_type = EXCLUDED.media_type,
    mimetype = EXCLUDED.mimetype,
    caption = EXCLUDED.caption,
    is_ptt = EXCLUDED.is_ptt,
    seconds = EXCLUDED.seconds,
    width = EXCLUDED.width,
    height = EXCLUDED.height,
    updated_at = now()
WHERE vo_requests.status = 'pending'
RETURNING *;

-- name: InsertVoRequestApproved :exec
INSERT INTO vo_requests (
    chat_jid, message_id, requester_jid, message_owner_jid, approval_message_id,
    status, url, direct_path, media_key, file_sha256, file_enc_sha256,
    media_type, mimetype, caption, is_ptt, seconds, width, height
)
VALUES (
    @chat_jid, @message_id, @requester_jid, @message_owner_jid, @approval_message_id,
    'approved', @url, @direct_path, @media_key, @file_sha256, @file_enc_sha256,
    @media_type, @mimetype, @caption, @is_ptt, @seconds, @width, @height
)
ON CONFLICT (chat_jid, message_id) DO UPDATE
SET status = 'approved',
    updated_at = now();

-- ClaimVoRequestForProcessing atomically transitions pending -> processing so
-- two concurrent reactions cannot process the same view-once request twice.
-- name: ClaimVoRequestForProcessing :one
UPDATE vo_requests
SET status = 'processing',
    updated_at = now()
WHERE id = $1 AND status = 'pending'
RETURNING *;

-- name: SetVoRequestStatus :exec
UPDATE vo_requests
SET status = $2,
    updated_at = now()
WHERE id = $1;
