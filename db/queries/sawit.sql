-- name: EnsureSawitProfile :exec
INSERT INTO sawit_profiles (participant_id)
VALUES ($1)
ON CONFLICT (participant_id) DO NOTHING;

-- name: GetSawitProfile :one
SELECT sp.participant_id, sp.height, sp.last_grow_date,
       sp.attack_total, sp.attack_win, sp.attack_acquired_height, sp.attack_lost_height,
       sp.created_at, sp.updated_at,
       coalesce(nullif(c.custom_name, ''), nullif(c.push_name, ''), c.jid)::text AS display_name
FROM sawit_profiles sp
JOIN participants p ON p.id = sp.participant_id
JOIN contacts c ON c.id = p.contact_id
WHERE sp.participant_id = $1;

-- name: GetSawitProfileForUpdate :one
SELECT participant_id, height, last_grow_date,
       attack_total, attack_win, attack_acquired_height, attack_lost_height,
       created_at, updated_at
FROM sawit_profiles
WHERE participant_id = $1
FOR UPDATE;

-- ListSawitProfilesForUpdate always locks in ascending participant_id order
-- to prevent deadlocks between concurrent transfers or attacks.
-- name: ListSawitProfilesForUpdate :many
SELECT participant_id, height, last_grow_date,
       attack_total, attack_win, attack_acquired_height, attack_lost_height,
       created_at, updated_at
FROM sawit_profiles
WHERE participant_id = ANY(@participant_ids::bigint[])
ORDER BY participant_id ASC
FOR UPDATE;

-- name: UpdateSawitGrow :one
UPDATE sawit_profiles
SET height = $2,
    last_grow_date = $3,
    updated_at = now()
WHERE participant_id = $1
RETURNING participant_id, height, last_grow_date,
          attack_total, attack_win, attack_acquired_height, attack_lost_height,
          created_at, updated_at;

-- name: UpdateSawitHeight :one
UPDATE sawit_profiles
SET height = $2,
    updated_at = now()
WHERE participant_id = $1
RETURNING participant_id, height, last_grow_date,
          attack_total, attack_win, attack_acquired_height, attack_lost_height,
          created_at, updated_at;

-- name: ApplySawitAttackOutcome :one
UPDATE sawit_profiles
SET height = $2,
    attack_total = $3,
    attack_win = $4,
    attack_acquired_height = $5,
    attack_lost_height = $6,
    updated_at = now()
WHERE participant_id = $1
RETURNING participant_id, height, last_grow_date,
          attack_total, attack_win, attack_acquired_height, attack_lost_height,
          created_at, updated_at;

-- name: GetSawitRank :one
SELECT (COUNT(*) + 1)::bigint AS rank
FROM sawit_profiles sp
JOIN participants p ON p.id = sp.participant_id
WHERE p.group_id = @group_id
  AND p.role <> 'left'
  AND (
      sp.height > @target_height
      OR (sp.height = @target_height AND sp.updated_at < @target_updated_at)
  );

-- name: ListSawitLeaderboardDesc :many
SELECT sp.participant_id, sp.height, sp.updated_at,
       coalesce(nullif(c.custom_name, ''), nullif(c.push_name, ''), c.jid)::text AS display_name
FROM sawit_profiles sp
JOIN participants p ON p.id = sp.participant_id
JOIN contacts c ON c.id = p.contact_id
WHERE p.group_id = $1
  AND p.role <> 'left'
ORDER BY sp.height DESC, sp.updated_at ASC
LIMIT $2;

-- name: ListSawitLeaderboardAsc :many
SELECT sp.participant_id, sp.height, sp.updated_at,
       coalesce(nullif(c.custom_name, ''), nullif(c.push_name, ''), c.jid)::text AS display_name
FROM sawit_profiles sp
JOIN participants p ON p.id = sp.participant_id
JOIN contacts c ON c.id = p.contact_id
WHERE p.group_id = $1
  AND p.role <> 'left'
ORDER BY sp.height ASC, sp.updated_at DESC
LIMIT $2;

-- name: CreateSawitAttack :one
INSERT INTO sawit_attacks (group_id, challenger_id, message_id, attack_size)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetSawitAttackByMessage :one
SELECT *
FROM sawit_attacks
WHERE group_id = $1 AND message_id = $2;

-- name: GetSawitAttackForUpdate :one
SELECT *
FROM sawit_attacks
WHERE group_id = $1 AND message_id = $2
FOR UPDATE;

-- name: ResolveSawitAttack :execrows
UPDATE sawit_attacks
SET acceptor_id = $2,
    is_attacker_win = $3,
    updated_at = now()
WHERE id = $1
  AND is_attacker_win IS NULL;
