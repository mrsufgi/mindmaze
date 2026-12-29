-- Two servers that start together would wait for each other's tables.
SELECT pg_advisory_xact_lock(hashtext('schema'));

CREATE TABLE IF NOT EXISTS team (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS member (
  user_id text PRIMARY KEY,
  display_name text NOT NULL,
  role text NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'member')),
  token_sha256 text UNIQUE
);

-- The name the member signs in to the proxy with, in lower case.
ALTER TABLE member ADD COLUMN IF NOT EXISTS login text UNIQUE;

CREATE TABLE IF NOT EXISTS invite (
  token_sha256 text PRIMARY KEY,
  user_id text NOT NULL REFERENCES member,
  expires_at timestamptz NOT NULL,
  used_at timestamptz
);

ALTER TABLE team ADD COLUMN IF NOT EXISTS created_at timestamptz NOT NULL DEFAULT clock_timestamp();
CREATE UNIQUE INDEX IF NOT EXISTS team_name ON team (name);

CREATE TABLE IF NOT EXISTS membership (
  team_id uuid NOT NULL REFERENCES team,
  user_id text NOT NULL REFERENCES member,
  PRIMARY KEY (team_id, user_id)
);
CREATE INDEX IF NOT EXISTS membership_user ON membership (user_id);

-- How claude-mem marks a note about how its author felt, or one with something sensitive in it. A model writes the type,
-- at times with more around the name.
CREATE OR REPLACE FUNCTION private_type(text) RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT $1 LIKE ANY ('{%frustration%,%emotional_signal%,%sensitiv%}')
$$;

-- Keep a formerly hidden note private, even if this hides older shared notes until backfill or open.
DO $$
BEGIN
  IF EXISTS (SELECT FROM information_schema.columns WHERE table_schema = current_schema()
      AND table_name = 'member' AND column_name = 'active') THEN
    UPDATE observation SET created_at = now() WHERE created_at > now();
    UPDATE work_entry SET created_at = now() WHERE created_at > now();
    INSERT INTO membership SELECT (SELECT id FROM team ORDER BY created_at, id LIMIT 1), user_id FROM member WHERE active;
    WITH hidden AS MATERIALIZED (
      SELECT user_id, project_key, max(created_at) AS latest FROM (
        SELECT user_id, project_key, created_at FROM observation WHERE shared_at IS NULL
        UNION ALL
        SELECT user_id, project_key, created_at FROM work_entry WHERE shared_at IS NULL
      ) rows GROUP BY user_id, project_key
    )
    UPDATE share s SET since = greatest(s.since, (
      SELECT max(latest) + interval '1 microsecond' FROM hidden
      WHERE hidden.user_id = s.user_id AND s.project_key IN (hidden.project_key, '*')
    ));
    ALTER TABLE share ADD COLUMN team_id uuid;
    UPDATE share SET team_id = (SELECT id FROM team ORDER BY created_at, id LIMIT 1);
    ALTER TABLE share ALTER COLUMN team_id SET NOT NULL;
    ALTER TABLE share DROP CONSTRAINT share_pkey, DROP CONSTRAINT share_user_id_fkey;
    ALTER TABLE share ADD PRIMARY KEY (team_id, user_id, project_key);
    ALTER TABLE share ADD FOREIGN KEY (team_id, user_id) REFERENCES membership ON DELETE CASCADE;
    DROP FUNCTION IF EXISTS filtered(timestamptz, text[], text[]);
    DROP VIEW IF EXISTS feed;
    DROP VIEW IF EXISTS work_feed;
    DROP TRIGGER IF EXISTS queue_vector ON observation;
    DROP INDEX IF EXISTS observation_project_recent, observation_member_recent;
    ALTER TABLE observation DROP COLUMN shared_at;
    ALTER TABLE work_entry DROP COLUMN shared_at;
    ALTER TABLE member DROP COLUMN active;
    -- Filled again below, with the vectors it has. The new table takes the names of its indexes and constraints.
    DROP INDEX IF EXISTS embedding_bits, embedding_waiting;
    ALTER TABLE IF EXISTS embedding DROP CONSTRAINT embedding_pkey, DROP CONSTRAINT embedding_note_id_fkey,
      ALTER note_id DROP NOT NULL, ALTER user_id DROP NOT NULL;
    ALTER TABLE IF EXISTS embedding RENAME TO embedding_before_teams;
  END IF;
END $$;

CREATE TABLE IF NOT EXISTS share (
  team_id uuid NOT NULL,
  user_id text NOT NULL,
  project_key text NOT NULL,
  since timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (team_id, user_id, project_key),
  FOREIGN KEY (team_id, user_id) REFERENCES membership ON DELETE CASCADE
);

-- Postgres does not count the rows of tables this small by itself. It then expects hundreds of people, and reads every
-- note to show the latest few.
ALTER TABLE member SET (autovacuum_analyze_threshold = 0);
ALTER TABLE share SET (autovacuum_analyze_threshold = 0);
ALTER TABLE membership SET (autovacuum_analyze_threshold = 0);

CREATE TABLE IF NOT EXISTS checkpoint (
  user_id text PRIMARY KEY REFERENCES member,
  epoch text NOT NULL,
  through_seq numeric NOT NULL
);

CREATE SEQUENCE IF NOT EXISTS feed_id;
CREATE SEQUENCE IF NOT EXISTS backfill_run_id;

-- Holds private notes too. Teammates read only through feed.
CREATE TABLE IF NOT EXISTS observation (
  id bigint PRIMARY KEY DEFAULT nextval('feed_id'),
  user_id text NOT NULL REFERENCES member,
  doc_id text NOT NULL,
  memory_session_id text,
  project text NOT NULL,
  project_key text NOT NULL,
  merged_into_project text,
  type text NOT NULL,
  title text NOT NULL,
  narrative text,
  created_at timestamptz NOT NULL,
  search tsvector,
  UNIQUE (user_id, doc_id)
);
CREATE INDEX IF NOT EXISTS observation_search ON observation USING gin (search);
CREATE INDEX IF NOT EXISTS observation_project_recent ON observation (project_key, user_id, created_at DESC)
  INCLUDE (id, type);
CREATE INDEX IF NOT EXISTS observation_member_recent ON observation (user_id, created_at DESC)
  INCLUDE (id, project_key, type);
-- A remap finds notes by project, by session or by both.
CREATE INDEX IF NOT EXISTS observation_project_session ON observation (user_id, project, memory_session_id);

-- The last part of every path in lower case. An index takes no key of more than 2,700 bytes.
CREATE OR REPLACE FUNCTION file_names(paths text[]) RETURNS text[] LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT array_agg(left(lower(regexp_replace(path, '^.*/', '')), 255)) FROM unnest(paths) path
$$;

-- What a search does not score, kept out of observation because wider rows would slow it. Holds private notes too:
-- read it only for notes of feed.
CREATE TABLE IF NOT EXISTS detail (
  note_id bigint PRIMARY KEY REFERENCES observation ON DELETE CASCADE,
  subtitle text,
  facts text[],
  files text[],
  names text[] GENERATED ALWAYS AS (file_names(files)) STORED
);
CREATE INDEX IF NOT EXISTS detail_names ON detail USING gin (names);
ALTER TABLE detail ADD COLUMN IF NOT EXISTS pictures text[];
CREATE INDEX IF NOT EXISTS detail_pictures ON detail USING gin (pictures) WHERE pictures IS NOT NULL;

-- Holds the pictures of private notes too: show one only to its owner, or for a note of feed. A picture and the notes
-- that name it arrive on their own, so no key ties them.
CREATE TABLE IF NOT EXISTS picture (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES member,
  recipe text NOT NULL,
  encoder text NOT NULL,
  width integer NOT NULL,
  height integer NOT NULL,
  webp bytea NOT NULL
);
-- WebP does not get smaller.
ALTER TABLE picture ALTER webp SET STORAGE EXTERNAL;
CREATE INDEX IF NOT EXISTS picture_member ON picture (user_id);

-- One row per note that is not of a private type. It repeats the project and the time, so that a search passes over the
-- notes its reader may not see before it picks the nearest ones. A search reads every row of the index, and the notes
-- themselves would make that slow.
CREATE EXTENSION IF NOT EXISTS vector;
CREATE TABLE IF NOT EXISTS embedding (
  note_id bigint PRIMARY KEY REFERENCES observation ON DELETE CASCADE,
  user_id text NOT NULL,
  project_key text NOT NULL,
  created_at timestamptz NOT NULL,
  -- Of title and narrative. Null while it waits for the model.
  vector halfvec(384),
  bits bit(384) GENERATED ALWAYS AS (binary_quantize(vector)::bit(384)) STORED
) WITH (autovacuum_vacuum_scale_factor = 0.01, autovacuum_vacuum_insert_scale_factor = 0.01);
DO $$ BEGIN
  IF to_regclass('embedding_before_teams') IS NOT NULL THEN
    INSERT INTO embedding (note_id, user_id, project_key, created_at, vector)
      SELECT o.id, o.user_id, o.project_key, o.created_at, e.vector
      FROM observation o LEFT JOIN embedding_before_teams e ON e.note_id = o.id
      WHERE NOT private_type(o.type);
    DROP TABLE embedding_before_teams;
  END IF;
END $$;
-- With created_at in the key the rows would be read out of the table's order, which makes a search a sixth slower.
CREATE INDEX IF NOT EXISTS embedding_bits ON embedding (user_id, project_key) INCLUDE (created_at, note_id, bits)
  WHERE vector IS NOT NULL;
CREATE INDEX IF NOT EXISTS embedding_waiting ON embedding (note_id) WHERE vector IS NULL;

CREATE OR REPLACE FUNCTION queue_vector() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT private_type(NEW.type) THEN
    INSERT INTO embedding (note_id, user_id, project_key, created_at) VALUES (NEW.id, NEW.user_id, NEW.project_key, NEW.created_at)
    ON CONFLICT (note_id) DO UPDATE SET project_key = EXCLUDED.project_key,
      vector = CASE WHEN (OLD.title, OLD.narrative) IS DISTINCT FROM (NEW.title, NEW.narrative) THEN NULL ELSE embedding.vector END;
  ELSE
    DELETE FROM embedding WHERE note_id = NEW.id;
  END IF;
  RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER queue_vector AFTER INSERT OR UPDATE OF type, title, narrative, project_key ON observation
  FOR EACH ROW EXECUTE FUNCTION queue_vector();

CREATE TABLE IF NOT EXISTS work_entry (
  id bigint PRIMARY KEY DEFAULT nextval('feed_id'),
  user_id text NOT NULL REFERENCES member,
  doc_id text NOT NULL,
  project text NOT NULL,
  project_key text NOT NULL,
  list_name text NOT NULL,
  fields jsonb NOT NULL,
  created_at timestamptz NOT NULL,
  UNIQUE (user_id, doc_id)
);

-- The notes teams can read, written since $2, of one of the types $3 and with one of the files $4. Null matches every
-- note. A path is matched from its end, as people keep a project in different places: a/b.go finds /srv/a/b.go and not
-- /srv/aa/b.go. Postgres puts both functions into the query that calls them, so they cost what a view would.
CREATE OR REPLACE FUNCTION feed(teams uuid[], since timestamptz DEFAULT NULL, types text[] DEFAULT NULL,
  files text[] DEFAULT NULL) RETURNS TABLE (
  id bigint, user_id text, doc_id text, memory_session_id text, project text, project_key text,
  merged_into_project text, type text, title text, narrative text, created_at timestamptz,
  search tsvector, display_name text) LANGUAGE sql STABLE PARALLEL SAFE AS $$
  SELECT o.id, o.user_id, o.doc_id, o.memory_session_id, o.project, o.project_key, o.merged_into_project,
    o.type, o.title, o.narrative, o.created_at, o.search, m.display_name
  FROM observation o JOIN member m USING (user_id)
  WHERE NOT private_type(o.type)
    AND EXISTS (SELECT FROM share s WHERE s.team_id = ANY ($1) AND s.user_id = o.user_id
      AND s.project_key IN (o.project_key, '*') AND s.since <= o.created_at)
    AND ($2 IS NULL OR o.created_at >= $2) AND ($3 IS NULL OR o.type = ANY ($3)) AND ($4 IS NULL OR o.id IN (
      -- With names alone the index has the answer. Only a folder needs a look at the whole path.
      SELECT note_id FROM detail d WHERE names && file_names($4) AND (file_names($4) @> $4 OR EXISTS (
        SELECT FROM unnest(d.files) had, unnest($4) asked WHERE right('/' || lower(had), length(asked) + 1) = '/' || asked))))
$$;

-- Queues the notes from before there were vectors, once. No note changes meanwhile: making the trigger locked them.
INSERT INTO embedding (note_id, user_id, project_key, created_at)
SELECT id, user_id, project_key, created_at FROM observation
WHERE NOT EXISTS (SELECT FROM embedding) AND NOT private_type(type);

CREATE OR REPLACE FUNCTION work_feed(uuid[]) RETURNS TABLE (
  id bigint, user_id text, doc_id text, project text, project_key text, list_name text, fields jsonb,
  created_at timestamptz, display_name text) LANGUAGE sql STABLE PARALLEL SAFE AS $$
  SELECT w.id, w.user_id, w.doc_id, w.project, w.project_key, w.list_name, w.fields, w.created_at, m.display_name
  FROM work_entry w JOIN member m USING (user_id)
  WHERE EXISTS (SELECT FROM share s WHERE s.team_id = ANY ($1) AND s.user_id = w.user_id
    AND s.project_key IN (w.project_key, '*') AND s.since <= w.created_at)
$$;
