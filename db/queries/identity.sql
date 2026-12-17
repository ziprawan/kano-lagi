-- name: GetContactByJID :one
SELECT id, jid, push_name, custom_name, confess_group_id, created_at, updated_at
FROM contacts
WHERE jid = $1;

-- UpsertContact inserts a new contact or updates push_name only when it actually
-- changed, avoiding unnecessary disk writes on every incoming message.
-- name: UpsertContact :one
WITH upserted AS (
    INSERT INTO contacts (jid, push_name)
    VALUES (@jid::text, @push_name::text)
    ON CONFLICT (jid) DO UPDATE
    SET push_name = EXCLUDED.push_name,
        updated_at = now()
    WHERE EXCLUDED.push_name <> ''
      AND contacts.push_name IS DISTINCT FROM EXCLUDED.push_name
    RETURNING id, jid, push_name, custom_name, confess_group_id, created_at, updated_at
)
SELECT id, jid, push_name, custom_name, confess_group_id, created_at, updated_at FROM upserted
UNION ALL
SELECT id, jid, push_name, custom_name, confess_group_id, created_at, updated_at
FROM contacts
WHERE jid = @jid::text
LIMIT 1;

-- name: InsertContactsIgnore :exec
INSERT INTO contacts (jid)
SELECT unnest(@jids::text[])
ON CONFLICT (jid) DO NOTHING;

-- name: ListContactsByJIDs :many
SELECT id, jid, push_name, custom_name, confess_group_id, created_at, updated_at
FROM contacts
WHERE jid = ANY(@jids::text[]);

-- BulkUpsertContactPushNames expects callers to sort arrays by JID to avoid deadlocks.
-- name: BulkUpsertContactPushNames :exec
INSERT INTO contacts (jid, push_name)
SELECT unnest(@jids::text[]), unnest(@push_names::text[])
ON CONFLICT (jid) DO UPDATE
SET push_name = EXCLUDED.push_name,
    updated_at = now()
WHERE EXCLUDED.push_name <> ''
  AND contacts.push_name IS DISTINCT FROM EXCLUDED.push_name;

-- name: SetContactConfessGroup :exec
UPDATE contacts
SET confess_group_id = @confess_group_id,
    updated_at = now()
WHERE id = @id;

-- name: ListEligibleConfessGroups :many
SELECT g.id, g.jid, g.name, g.community_id, g.is_announcement, g.is_game_allowed, g.is_confess_allowed, g.created_at, g.updated_at
FROM participants p
JOIN groups g ON g.id = p.group_id
WHERE p.contact_id = @contact_id
  AND p.role <> 'left'
  AND NOT g.is_announcement
  AND g.is_confess_allowed
ORDER BY g.id ASC;

-- name: GetCommunityByJID :one
SELECT id, jid, name, created_at, updated_at
FROM communities
WHERE jid = $1;

-- name: UpsertCommunity :one
INSERT INTO communities (jid, name)
VALUES ($1, $2)
ON CONFLICT (jid) DO UPDATE
SET name = EXCLUDED.name,
    updated_at = now()
RETURNING id, jid, name, created_at, updated_at;

-- name: GetGroupByJID :one
SELECT id, jid, name, community_id, is_announcement, is_game_allowed, is_confess_allowed, created_at, updated_at
FROM groups
WHERE jid = $1;

-- name: GetGroupByID :one
SELECT id, jid, name, community_id, is_announcement, is_game_allowed, is_confess_allowed, created_at, updated_at
FROM groups
WHERE id = $1;

-- name: ListAllGroups :many
SELECT id, jid, name, community_id, is_announcement, is_game_allowed, is_confess_allowed, created_at, updated_at
FROM groups
WHERE jid LIKE '%@g.us'
ORDER BY id ASC;

-- UpsertGroup updates group metadata; when preserve_community is true (e.g. parent
-- community lookup failed transiently), existing community_id is kept intact.
-- name: UpsertGroup :one
INSERT INTO groups (jid, name, community_id, is_announcement)
VALUES (@jid, @name, @community_id, @is_announcement)
ON CONFLICT (jid) DO UPDATE
SET name = EXCLUDED.name,
    community_id = CASE
        WHEN @preserve_community::boolean THEN groups.community_id
        ELSE EXCLUDED.community_id
    END,
    is_announcement = EXCLUDED.is_announcement,
    updated_at = now()
RETURNING id, jid, name, community_id, is_announcement, is_game_allowed, is_confess_allowed, created_at, updated_at;

-- name: UpdateGroupMeta :one
UPDATE groups
SET name = @name,
    is_announcement = @is_announcement,
    updated_at = now()
WHERE id = @id
RETURNING id, jid, name, community_id, is_announcement, is_game_allowed, is_confess_allowed, created_at, updated_at;

-- name: SetGroupGameAllowed :one
UPDATE groups
SET is_game_allowed = $2,
    updated_at = now()
WHERE id = $1
RETURNING id, jid, name, community_id, is_announcement, is_game_allowed, is_confess_allowed, created_at, updated_at;

-- name: SetGroupConfessAllowed :one
UPDATE groups
SET is_confess_allowed = $2,
    updated_at = now()
WHERE id = $1
RETURNING id, jid, name, community_id, is_announcement, is_game_allowed, is_confess_allowed, created_at, updated_at;

-- UpsertParticipants expects callers to sort contact_ids ascending to avoid deadlocks.
-- Existing 'manager' roles are preserved when incoming WhatsApp role is 'member'.
-- name: UpsertParticipants :exec
INSERT INTO participants (group_id, contact_id, role)
SELECT @group_id::bigint, unnest(@contact_ids::bigint[]), unnest(@roles::text[])
ON CONFLICT (group_id, contact_id) DO UPDATE
SET role = CASE
        WHEN participants.role = 'manager' AND EXCLUDED.role = 'member' THEN 'manager'
        ELSE EXCLUDED.role
    END,
    updated_at = now()
WHERE participants.role IS DISTINCT FROM (
    CASE
        WHEN participants.role = 'manager' AND EXCLUDED.role = 'member' THEN 'manager'
        ELSE EXCLUDED.role
    END
);

-- name: MarkMissingParticipantsLeft :exec
UPDATE participants
SET role = 'left',
    updated_at = now()
WHERE group_id = @group_id
  AND role <> 'left'
  AND NOT (contact_id = ANY(@active_contact_ids::bigint[]));

-- name: UpdateParticipantsRole :exec
UPDATE participants
SET role = @role::text,
    updated_at = now()
WHERE group_id = @group_id
  AND contact_id = ANY(@contact_ids::bigint[])
  AND role IS DISTINCT FROM @role::text;

-- name: GetParticipantByContact :one
SELECT p.id, p.group_id, p.contact_id, p.role, p.created_at, p.updated_at,
       c.jid AS contact_jid, c.push_name, c.custom_name
FROM participants p
JOIN contacts c ON c.id = p.contact_id
WHERE p.group_id = $1 AND p.contact_id = $2;

-- name: GetParticipantByJID :one
SELECT p.id, p.group_id, p.contact_id, p.role, p.created_at, p.updated_at,
       c.jid AS contact_jid, c.push_name, c.custom_name
FROM participants p
JOIN contacts c ON c.id = p.contact_id
WHERE p.group_id = $1 AND c.jid = $2;
