-- $1 the question, $2 the engineers to search (empty for all), $3 how many notes to return, $4 the question's vector
-- (null to search by words only), $5 $6 $7 the filters since, types and files
-- (null for all notes), $8 the teams of the reader.
-- By words: the question's rarest words pick the notes, then all its words score them with BM25 (k1 1.2, b 0.75).
-- By meaning: the notes whose vectors point the same way as the question's. The places in both lists are added up.
WITH kept AS MATERIALIZED (
  -- What the filters leave. Without one this is not read, as all notes would take long.
  SELECT id FROM feed($8, $5, $6, $7)
  WHERE num_nonnulls($5::timestamptz, $6::text[], $7::text[]) > 0 AND (cardinality($2::text[]) = 0 OR user_id = ANY ($2))
), total AS MATERIALIZED (
  SELECT every, CASE WHEN num_nonnulls($5, $6, $7) > 0 THEN (SELECT greatest(count(*), 1) FROM kept)
    WHEN cardinality($2) = 0 THEN every
    ELSE (SELECT greatest(count(*), 1) FROM observation WHERE user_id = ANY ($2)) END AS asked
  FROM (SELECT greatest(reltuples, 1)::float8 AS every FROM pg_class WHERE oid = 'observation'::regclass) c
), common AS MATERIALIZED (
  -- Postgres's own estimate of the share of notes that hold a word. It lists only the 1,000 most common.
  SELECT e.word, e.share
  FROM pg_stats s, unnest(s.most_common_elems::text::text[], s.most_common_elem_freqs) e (word, share)
  WHERE s.tablename = 'observation' AND s.attname = 'search' AND e.word IS NOT NULL
), word AS MATERIALIZED (
  -- An unlisted word counts as in 0.5% of the notes. One that no asked engineer used, or no note the filters leave,
  -- would pick nothing, so it is left out. Checking a common word takes up to 0.1 s and matters only for those.
  SELECT w.lexeme, coalesce(c.share, 0.005) AS share
  FROM total t CROSS JOIN unnest(to_tsvector('english', $1)) w LEFT JOIN common c ON c.word = w.lexeme
  WHERE (c.share > 0.05 AND cardinality($2) = 0 AND num_nonnulls($5, $6, $7) = 0) OR CASE
    -- Reads the notes the filters leave or the notes that hold the word, whichever are fewer.
    WHEN num_nonnulls($5, $6, $7) > 0 AND t.asked < coalesce(c.share, 0.005) * t.every THEN EXISTS (
      SELECT FROM kept WHERE (SELECT search @@ quote_literal(w.lexeme)::tsquery FROM observation o WHERE o.id = kept.id))
    -- Without MATERIALIZED, Postgres expects to meet any word soon and reads every note for one that nobody wrote.
    ELSE EXISTS (
      WITH holds AS MATERIALIZED (
        SELECT FROM feed($8, $5, $6, $7) f WHERE f.search @@ quote_literal(w.lexeme)::tsquery
          AND (cardinality($2) = 0 OR f.user_id = ANY ($2)))
      SELECT FROM holds) END
), rare AS MATERIALIZED (
  -- As many words as together hold about 100,000 notes, to read about as much however large the table gets.
  -- The rarest word always counts, even one that holds more.
  SELECT lexeme FROM (
    SELECT lexeme, row_number() OVER up AS nth, sum(share) OVER up AS total
    FROM word WINDOW up AS (ORDER BY share, lexeme)) w, total t
  WHERE nth = 1 OR w.total * t.every <= 100000
), matched AS MATERIALIZED (
  SELECT f.id, f.user_id, r.lexeme
  FROM rare r JOIN feed($8, $5, $6, $7) f ON f.search @@ quote_literal(r.lexeme)::tsquery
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
  SELECT f.id, f.user_id, s.score
  FROM candidate JOIN feed($8) f USING (id)
  CROSS JOIN LATERAL (SELECT tsvector_to_array(to_tsvector('english', f.title)) AS words OFFSET 0) title
  CROSS JOIN LATERAL (
    -- A note holds 90 different words on average. A word in the title counts as two more uses.
    SELECT sum(weight * uses * 2.2 / (uses + 0.3 + 0.9 * length(f.search) / 90)) AS score
    FROM (
      SELECT w.weight, cardinality(n.positions) + CASE WHEN n.lexeme = ANY (title.words) THEN 2 ELSE 0 END AS uses
      FROM unnest(f.search) n JOIN weight w USING (lexeme)) u) s
), by_words AS (
  SELECT id, user_id, row_number() OVER (ORDER BY score DESC, id DESC) AS place, score >= max(score) OVER () / 2 AS good
  FROM scored
), shared AS MATERIALIZED (
  SELECT user_id, project_key, min(since) AS since FROM share
  WHERE $4::real[] IS NOT NULL AND team_id = ANY ($8)
    AND (cardinality($2) = 0 OR user_id = ANY ($2))
  GROUP BY user_id, project_key
), nearest AS MATERIALIZED (
  -- One bit a number is enough to pick each engineer's nearest 1,000 and quick to compare. The whole vectors then put
  -- them in order. A person can share all projects from one day and some of them from an earlier one: those notes come
  -- second.
  SELECT n.note_id
  FROM (SELECT user_id, min(since) FILTER (WHERE project_key = '*') AS all_since FROM shared GROUP BY user_id) m
  CROSS JOIN LATERAL (
    SELECT note_id FROM (
      SELECT note_id, bits FROM embedding
      WHERE user_id = m.user_id AND vector IS NOT NULL AND created_at >= m.all_since
      UNION ALL
      SELECT e.note_id, e.bits FROM shared s JOIN embedding e USING (user_id, project_key)
      WHERE s.user_id = m.user_id AND s.project_key <> '*' AND e.vector IS NOT NULL
        AND e.created_at >= s.since AND (m.all_since IS NULL OR e.created_at < m.all_since)
    ) visible
    WHERE num_nonnulls($5, $6, $7) = 0 OR note_id IN (SELECT id FROM kept)
    ORDER BY bits <~> binary_quantize($4::real[]::halfvec(384))::bit(384), note_id DESC LIMIT 1000
  ) n
), by_meaning AS (
  SELECT id, user_id, row_number() OVER (ORDER BY nearness DESC, id DESC) AS place
  FROM (
    SELECT note_id AS id, user_id, -(vector <#> $4::real[]::halfvec(384)) AS nearness
    FROM nearest CROSS JOIN LATERAL (SELECT user_id, vector FROM embedding WHERE note_id = nearest.note_id OFFSET 0) e) n
  -- The nearest note to a question nobody wrote about reaches 0.68.
  WHERE nearness > 0.68
), merged AS (
  SELECT id, user_id, coalesce(1 / (60.0 + w.place), 0) + coalesce(1 / (60.0 + m.place), 0) AS score,
    m.id IS NOT NULL OR w.good AS good
  FROM by_words w FULL JOIN by_meaning m USING (id, user_id)
), picked AS (
  -- An engineer with a note that is near in meaning, or scores at least half of the top one, is in the answer.
  SELECT id, nth = 1 AND good AS first_good, row_number() OVER (ORDER BY nth = 1 AND good DESC, score DESC, id DESC) AS place
  FROM (SELECT *, row_number() OVER (PARTITION BY user_id ORDER BY good DESC, score DESC, id DESC) AS nth FROM merged) m
  ORDER BY place LIMIT $3 + 22
)
SELECT f.id::text, user_id, display_name, project, type, title, narrative, created_at
FROM picked JOIN feed($8) f USING (id)
-- Agents open decisions and bugfixes more often than their share of the answers.
ORDER BY first_good DESC, (60 + place) / CASE WHEN NOT first_good AND type IN ('decision', 'bugfix') THEN 1.2 ELSE 1.0 END, place
LIMIT $3
