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
