-- $1 the question, $2 the engineers to search (empty for all), $3 how many notes to return.
-- The question's rarest words pick the notes, then all its words score them with BM25 (k1 1.2, b 0.75).
WITH total AS MATERIALIZED (
  SELECT every, CASE WHEN cardinality($2::text[]) = 0 THEN every
    ELSE (SELECT greatest(count(*), 1) FROM observation WHERE user_id = ANY ($2)) END AS asked
  FROM (SELECT greatest(reltuples, 1)::float8 AS every FROM pg_class WHERE oid = 'observation'::regclass) c
), common AS MATERIALIZED (
  -- Postgres's own estimate of the share of notes that hold a word. It lists only the 1,000 most common.
  SELECT e.word, e.share
  FROM pg_stats s, unnest(s.most_common_elems::text::text[], s.most_common_elem_freqs) e (word, share)
  WHERE s.tablename = 'observation' AND s.attname = 'search' AND e.word IS NOT NULL
), word AS MATERIALIZED (
  -- An unlisted word counts as in 0.5% of the notes. One that no asked engineer used would pick nothing, so
  -- it is left out. Checking a common word takes up to 0.1 s and matters only for named engineers.
  SELECT w.lexeme, coalesce(c.share, 0.005) AS share
  FROM unnest(to_tsvector('english', $1)) w LEFT JOIN common c ON c.word = w.lexeme
  WHERE (c.share > 0.05 AND cardinality($2) = 0) OR EXISTS (
    SELECT FROM feed f WHERE f.search @@ quote_literal(w.lexeme)::tsquery
      AND (cardinality($2) = 0 OR f.user_id = ANY ($2)))
), rare AS MATERIALIZED (
  -- As many words as together hold about 100,000 notes, to read about as much however large the table gets.
  -- The rarest word always counts, even one that holds more.
  SELECT lexeme FROM (
    SELECT lexeme, row_number() OVER up AS nth, sum(share) OVER up AS total
    FROM word WINDOW up AS (ORDER BY share, lexeme)) w, total t
  WHERE nth = 1 OR w.total * t.every <= 100000
), matched AS MATERIALIZED (
  SELECT f.id, f.user_id, r.lexeme
  FROM rare r JOIN feed f ON f.search @@ quote_literal(r.lexeme)::tsquery
  WHERE cardinality($2) = 0 OR f.user_id = ANY ($2)
), weight AS MATERIALIZED (
  SELECT w.lexeme, ln(1 + t.asked / coalesce(m.notes, w.share * t.asked)) AS weight
  FROM total t CROSS JOIN word w
    LEFT JOIN (SELECT lexeme, count(*) AS notes FROM matched GROUP BY lexeme) m USING (lexeme)
), candidate AS MATERIALIZED (
  -- Scoring reads the whole note, so only each engineer's 1,000 most promising ones get that far.
  SELECT id FROM (
    SELECT id, row_number() OVER (PARTITION BY user_id ORDER BY sum(weight) DESC, id DESC) AS nth
    FROM matched JOIN weight USING (lexeme) GROUP BY id, user_id) c
  WHERE nth <= 1000
), scored AS (
  SELECT f.*, s.score, max(s.score) OVER () AS best,
    row_number() OVER (PARTITION BY f.user_id ORDER BY s.score DESC, f.id DESC) AS nth
  FROM candidate JOIN feed f USING (id)
  CROSS JOIN LATERAL (SELECT tsvector_to_array(to_tsvector('english', f.title)) AS words OFFSET 0) title
  CROSS JOIN LATERAL (
    -- A note holds 90 different words on average. A word in the title counts as two more uses.
    SELECT sum(weight * uses * 2.2 / (uses + 0.3 + 0.9 * length(f.search) / 90)) AS score
    FROM (
      SELECT w.weight, cardinality(n.positions) + CASE WHEN n.lexeme = ANY (title.words) THEN 2 ELSE 0 END AS uses
      FROM unnest(f.search) n JOIN weight w USING (lexeme)) u) s
)
-- An engineer whose best note scores at least half of the top one is in the answer.
SELECT id::text, user_id, display_name, project, type, title, narrative, created_at
FROM scored
ORDER BY nth = 1 AND score >= best / 2 DESC, score DESC
LIMIT $3
