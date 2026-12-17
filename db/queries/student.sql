-- name: SearchStudentsByNIMRange :many
SELECT id, nim, name, custom_name, major, faculty
FROM students
WHERE nim >= $1 AND nim <= $2
ORDER BY nim ASC
LIMIT 100;

-- name: SearchStudentsByNameSimilarity :many
SELECT id, nim, name, custom_name, major, faculty
FROM students
WHERE name % @query::text OR custom_name % @query::text
ORDER BY GREATEST(similarity(name, @query::text), similarity(custom_name, @query::text)) DESC, nim ASC
LIMIT 100;

-- name: FindStudentIDsByNIMs :many
SELECT id, nim
FROM students
WHERE nim = ANY(@nims::integer[]);

-- BulkUpsertStudents expects callers to deduplicate by both id and nim and sort
-- by id ascending. It skips rows whose nim already belongs to a different id,
-- preserves custom_name, never downgrades a known major/faculty to the unknown
-- placeholder, and skips no-op updates.
-- name: BulkUpsertStudents :execrows
WITH incoming AS (
    SELECT unnest(@ids::integer[]) AS id,
           unnest(@nims::integer[]) AS nim,
           unnest(@names::text[]) AS name,
           unnest(@majors::text[]) AS major,
           unnest(@faculties::text[]) AS faculty
)
INSERT INTO students (id, nim, name, major, faculty)
SELECT i.id, i.nim, i.name, i.major, i.faculty
FROM incoming i
WHERE NOT EXISTS (
    SELECT 1
    FROM students s
    WHERE s.nim = i.nim AND s.id <> i.id
)
ON CONFLICT (id) DO UPDATE
SET nim = EXCLUDED.nim,
    name = EXCLUDED.name,
    major = CASE
        WHEN EXCLUDED.major <> @unknown_major::text
             OR students.major IN ('', @unknown_major::text)
        THEN EXCLUDED.major
        ELSE students.major
    END,
    faculty = CASE
        WHEN EXCLUDED.faculty <> @unknown_faculty::text
             OR students.faculty IN ('', @unknown_faculty::text)
        THEN EXCLUDED.faculty
        ELSE students.faculty
    END
WHERE students.nim IS DISTINCT FROM EXCLUDED.nim
   OR students.name IS DISTINCT FROM EXCLUDED.name
   OR students.major IS DISTINCT FROM (
        CASE
            WHEN EXCLUDED.major <> @unknown_major::text
                 OR students.major IN ('', @unknown_major::text)
            THEN EXCLUDED.major
            ELSE students.major
        END
      )
   OR students.faculty IS DISTINCT FROM (
        CASE
            WHEN EXCLUDED.faculty <> @unknown_faculty::text
                 OR students.faculty IN ('', @unknown_faculty::text)
            THEN EXCLUDED.faculty
            ELSE students.faculty
        END
      );
