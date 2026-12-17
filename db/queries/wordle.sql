-- name: PickRandomWordleTarget :one
SELECT id, word, points, lang, is_target
FROM wordle_words
WHERE is_target = true AND lang = $1
ORDER BY random()
LIMIT 1;

-- name: PickAnyRandomWordleWord :one
SELECT id, word, points, lang, is_target
FROM wordle_words
WHERE lang = $1
ORDER BY random()
LIMIT 1;

-- name: FindWordleWordByUpper :one
SELECT id, word, points, lang, is_target
FROM wordle_words
WHERE upper(word) = upper($1) AND lang = $2
LIMIT 1;

-- name: InsertWordleWord :exec
INSERT INTO wordle_words (word, points, lang, is_target)
VALUES ($1, $2, $3, $4)
ON CONFLICT (word, lang) DO NOTHING;

-- name: InsertWordleGame :exec
INSERT INTO wordle_games (contact_id, word_id, play_date)
VALUES ($1, $2, $3)
ON CONFLICT (contact_id, play_date) DO NOTHING;

-- name: GetWordleGame :one
SELECT wg.id, wg.contact_id, wg.word_id, wg.play_date, wg.guesses, wg.created_at, wg.updated_at,
       ww.word AS target_word
FROM wordle_games wg
JOIN wordle_words ww ON ww.id = wg.word_id
WHERE wg.contact_id = $1 AND wg.play_date = $2;

-- name: GetWordleGameForUpdate :one
SELECT wg.id, wg.contact_id, wg.word_id, wg.play_date, wg.guesses, wg.created_at, wg.updated_at,
       ww.word AS target_word
FROM wordle_games wg
JOIN wordle_words ww ON ww.id = wg.word_id
WHERE wg.contact_id = $1 AND wg.play_date = $2
FOR UPDATE OF wg;

-- name: AppendWordleGuess :one
UPDATE wordle_games
SET guesses = array_append(guesses, $2::text),
    updated_at = now()
WHERE id = $1
  AND coalesce(array_length(guesses, 1), 0) < 6
RETURNING id, contact_id, word_id, play_date, guesses, created_at, updated_at;

-- BulkUpsertWordleWords expects callers to pass uppercased, deduplicated 5-letter
-- ASCII words (merging is_target with OR beforehand) so PostgreSQL never hits
-- "ON CONFLICT DO UPDATE command cannot affect row a second time".
-- name: BulkUpsertWordleWords :execrows
INSERT INTO wordle_words (word, points, lang, is_target)
SELECT unnest(@words::text[]),
       unnest(@points::integer[]),
       @lang::text,
       unnest(@is_targets::boolean[])
ON CONFLICT (word, lang) DO UPDATE
SET is_target = wordle_words.is_target OR EXCLUDED.is_target,
    points = EXCLUDED.points
WHERE wordle_words.is_target IS DISTINCT FROM (wordle_words.is_target OR EXCLUDED.is_target)
   OR wordle_words.points IS DISTINCT FROM EXCLUDED.points;

-- name: CountWordleWords :one
SELECT COUNT(*)::bigint AS total,
       COUNT(*) FILTER (WHERE is_target)::bigint AS targets
FROM wordle_words
WHERE lang = $1;
