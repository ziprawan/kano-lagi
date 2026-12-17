-- name: ListSixSubjectMap :many
SELECT code, subject_id
FROM six_subject_map
ORDER BY code ASC;

-- name: DeleteSixSubjectMapBySubjectID :exec
DELETE FROM six_subject_map
WHERE subject_id = $1;

-- name: UpsertSixSubjectMap :exec
INSERT INTO six_subject_map (code, subject_id)
VALUES ($1, $2)
ON CONFLICT (code) DO UPDATE
SET subject_id = EXCLUDED.subject_id;

-- name: UpsertSixMajor :exec
INSERT INTO six_majors (id, name, faculty)
VALUES ($1, $2, $3)
ON CONFLICT (id) DO UPDATE
SET name = EXCLUDED.name,
    faculty = EXCLUDED.faculty;

-- name: ListSixMajors :many
SELECT id, name, faculty
FROM six_majors
ORDER BY id ASC;

-- name: UpsertSixSemester :one
INSERT INTO six_semesters (year, term)
VALUES ($1, $2)
ON CONFLICT (year, term) DO UPDATE
SET year = EXCLUDED.year
RETURNING id, year, term, starts_at, ends_at;

-- name: CountSixActiveClassesInSemester :one
SELECT COUNT(*)::bigint
FROM six_subject_classes
WHERE semester_id = $1 AND is_active = true;

-- name: UpsertSixSubject :exec
INSERT INTO six_subjects (id, code, name, sks, category, curricula_year)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (id) DO UPDATE
SET code = EXCLUDED.code,
    name = EXCLUDED.name,
    sks = EXCLUDED.sks,
    category = EXCLUDED.category,
    curricula_year = EXCLUDED.curricula_year;

-- name: ListSixClassesBySemester :many
SELECT sc.id, sc.semester_id, sc.subject_id, sc.major_id, sc.class_number,
       sc.quota, sc.edunex_class_id, sc.teams_link, sc.lecturers, sc.constraints,
       sc.is_active, sc.updated_at,
       s.code AS subject_code, s.name AS subject_name, s.sks AS subject_sks
FROM six_subject_classes sc
JOIN six_subjects s ON s.id = sc.subject_id
WHERE sc.semester_id = $1
ORDER BY sc.id ASC;

-- name: ListSixSchedulesBySemester :many
SELECT cs.id, cs.subject_class_id, cs.starts_at, cs.ends_at, cs.activity, cs.method, cs.rooms
FROM six_class_schedules cs
JOIN six_subject_classes sc ON sc.id = cs.subject_class_id
WHERE sc.semester_id = $1
ORDER BY cs.subject_class_id ASC, cs.starts_at ASC, cs.id ASC;

-- name: UpsertSixSubjectClass :exec
INSERT INTO six_subject_classes (
    id, semester_id, subject_id, major_id, class_number,
    quota, edunex_class_id, teams_link, lecturers, constraints, is_active, updated_at
)
VALUES (
    @id, @semester_id, @subject_id, @major_id, @class_number,
    @quota, @edunex_class_id, @teams_link, @lecturers, @constraints, true, now()
)
ON CONFLICT (id) DO UPDATE
SET semester_id = EXCLUDED.semester_id,
    subject_id = EXCLUDED.subject_id,
    major_id = EXCLUDED.major_id,
    class_number = EXCLUDED.class_number,
    quota = EXCLUDED.quota,
    edunex_class_id = EXCLUDED.edunex_class_id,
    teams_link = EXCLUDED.teams_link,
    lecturers = EXCLUDED.lecturers,
    constraints = EXCLUDED.constraints,
    is_active = true,
    updated_at = now();

-- name: DeactivateSixSubjectClasses :exec
UPDATE six_subject_classes
SET is_active = false,
    updated_at = now()
WHERE id = ANY(@ids::integer[]);

-- name: UpsertSixClassSchedule :exec
INSERT INTO six_class_schedules (subject_class_id, starts_at, ends_at, activity, method, rooms)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (subject_class_id, starts_at, ends_at, activity, method) DO UPDATE
SET rooms = EXCLUDED.rooms;

-- name: DeleteSixClassSchedules :exec
DELETE FROM six_class_schedules
WHERE id = ANY(@ids::bigint[]);

-- name: GetSixEdunexCache :one
SELECT sems_ctx, subject_code, class_number, class_id, cached_at
FROM six_edunex_cache
WHERE sems_ctx = $1 AND subject_code = $2 AND class_number = $3;

-- UpsertSixEdunexCache preserves an existing non-null class_id so a transient
-- timeout returning NULL never clobbers a previously resolved Edunex class ID.
-- name: UpsertSixEdunexCache :exec
INSERT INTO six_edunex_cache (sems_ctx, subject_code, class_number, class_id, cached_at)
VALUES ($1, $2, $3, $4, now())
ON CONFLICT (sems_ctx, subject_code, class_number) DO UPDATE
SET class_id = COALESCE(EXCLUDED.class_id, six_edunex_cache.class_id),
    cached_at = now();

-- name: FindLatestSixClassByCodeAndNumber :one
SELECT sc.id, sc.class_number, sc.semester_id, sc.is_active,
       s.code AS subject_code, s.name AS subject_name,
       sem.year AS semester_year, sem.term AS semester_term
FROM six_subject_classes sc
JOIN six_subjects s ON s.id = sc.subject_id
JOIN six_semesters sem ON sem.id = sc.semester_id
WHERE upper(s.code) = upper($1)
  AND sc.class_number = $2
  AND sc.is_active = true
ORDER BY sem.year DESC, sem.term DESC, sc.id DESC
LIMIT 1;

-- name: InsertSixFollower :execrows
INSERT INTO six_class_followers (jid, subject_class_id)
VALUES ($1, $2)
ON CONFLICT (jid, subject_class_id) DO NOTHING;

-- name: DeleteSixFollower :execrows
DELETE FROM six_class_followers
WHERE jid = $1 AND subject_class_id = $2;

-- name: ListSixFollowersByJID :many
SELECT f.subject_class_id, sc.class_number, sc.is_active,
       s.code AS subject_code, s.name AS subject_name
FROM six_class_followers f
JOIN six_subject_classes sc ON sc.id = f.subject_class_id
JOIN six_subjects s ON s.id = sc.subject_id
WHERE f.jid = $1
ORDER BY s.code ASC, sc.class_number ASC;

-- name: ListSixFollowersByClassID :many
SELECT jid
FROM six_class_followers
WHERE subject_class_id = $1
ORDER BY jid ASC;

-- name: InsertSixReminder :execrows
INSERT INTO six_class_reminders (jid, subject_class_id, anchor_at_end, offset_minutes)
VALUES ($1, $2, $3, $4)
ON CONFLICT (jid, subject_class_id, anchor_at_end, offset_minutes) DO NOTHING;

-- name: DeleteSixReminder :execrows
DELETE FROM six_class_reminders
WHERE id = $1 AND jid = $2;

-- name: ListSixRemindersByJID :many
SELECT r.id, r.subject_class_id, r.anchor_at_end, r.offset_minutes,
       sc.class_number, s.code AS subject_code, s.name AS subject_name
FROM six_class_reminders r
JOIN six_subject_classes sc ON sc.id = r.subject_class_id
JOIN six_subjects s ON s.id = sc.subject_id
WHERE r.jid = $1
ORDER BY s.code ASC, sc.class_number ASC, r.offset_minutes ASC, r.id ASC;

-- ListDueSixReminders finds active schedule reminders whose alert timestamp falls
-- within (window_start, window_end] and that have not yet been delivered.
-- name: ListDueSixReminders :many
WITH candidates AS (
    SELECT r.id AS reminder_id,
           r.jid,
           r.anchor_at_end,
           r.offset_minutes,
           cs.id AS schedule_id,
           cs.starts_at,
           cs.ends_at,
           cs.activity,
           cs.method,
           cs.rooms,
           sc.class_number,
           sc.edunex_class_id,
           sc.teams_link,
           s.code AS subject_code,
           s.name AS subject_name,
           (
               (CASE WHEN r.anchor_at_end THEN cs.ends_at ELSE cs.starts_at END)
               + make_interval(mins => r.offset_minutes)
           )::timestamptz AS scheduled_for
    FROM six_class_reminders r
    JOIN six_subject_classes sc ON sc.id = r.subject_class_id
    JOIN six_subjects s ON s.id = sc.subject_id
    JOIN six_class_schedules cs ON cs.subject_class_id = sc.id
    WHERE sc.is_active = true
)
SELECT reminder_id, jid, anchor_at_end, offset_minutes,
       schedule_id, starts_at, ends_at, activity, method, rooms,
       class_number, edunex_class_id, teams_link,
       subject_code, subject_name, scheduled_for
FROM candidates c
WHERE c.scheduled_for > @window_start::timestamptz
  AND c.scheduled_for <= @window_end::timestamptz
  AND NOT EXISTS (
      SELECT 1
      FROM six_reminder_deliveries d
      WHERE d.reminder_id = c.reminder_id
        AND d.schedule_id = c.schedule_id
        AND d.scheduled_for = c.scheduled_for
  )
ORDER BY c.scheduled_for ASC, c.reminder_id ASC;

-- name: RecordSixReminderDelivery :exec
INSERT INTO six_reminder_deliveries (reminder_id, schedule_id, scheduled_for)
VALUES ($1, $2, $3)
ON CONFLICT (reminder_id, schedule_id, scheduled_for) DO NOTHING;
