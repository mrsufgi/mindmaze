-- Two servers that start together would wait for each other's tables.
SELECT pg_advisory_xact_lock(hashtext('schema'));

CREATE TABLE IF NOT EXISTS team (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL
);

CREATE TABLE IF NOT EXISTS member (
  user_id text PRIMARY KEY,
  display_name text NOT NULL,
  role text NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'member')),
  token_sha256 text UNIQUE,
  active boolean NOT NULL DEFAULT true
);

CREATE TABLE IF NOT EXISTS invite (
  token_sha256 text PRIMARY KEY,
  user_id text NOT NULL REFERENCES member,
  expires_at timestamptz NOT NULL,
  used_at timestamptz
);

-- One row per project a member shares. '*' means every project. `since` keeps older notes private.
CREATE TABLE IF NOT EXISTS share (
  user_id text NOT NULL REFERENCES member,
  project_key text NOT NULL,
  since timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, project_key)
);

-- Postgres does not count the rows of tables this small by itself. It then expects hundreds of people, and reads every
-- note to show the latest few. Now it counts them within two minutes.
ALTER TABLE member SET (autovacuum_analyze_threshold = 0);
ALTER TABLE share SET (autovacuum_analyze_threshold = 0);

CREATE TABLE IF NOT EXISTS checkpoint (
  user_id text PRIMARY KEY REFERENCES member,
  epoch text NOT NULL,
  through_seq numeric NOT NULL
);

CREATE SEQUENCE IF NOT EXISTS feed_id;
CREATE SEQUENCE IF NOT EXISTS backfill_run_id;

-- Holds private notes too. Teammates read only through the feed view.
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
  shared_at timestamptz,
  search tsvector,
  UNIQUE (user_id, doc_id)
);
CREATE INDEX IF NOT EXISTS observation_search ON observation USING gin (search);
CREATE INDEX IF NOT EXISTS observation_project_recent ON observation (project_key, user_id, created_at DESC)
  INCLUDE (id, type) WHERE shared_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS observation_member_recent ON observation (user_id, created_at DESC) WHERE shared_at IS NOT NULL;
-- A remap finds notes by project, by session or by both.
CREATE INDEX IF NOT EXISTS observation_project_session ON observation (user_id, project, memory_session_id);

-- The last part of every path in lower case. An index takes no key of more than 2,700 bytes.
CREATE OR REPLACE FUNCTION file_names(paths text[]) RETURNS text[] LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT array_agg(left(lower(regexp_replace(path, '^.*/', '')), 255)) FROM unnest(paths) path
$$;

-- What a search does not score, kept out of observation because wider rows would slow it. Holds private notes too:
-- read it only for notes of the feed view.
CREATE TABLE IF NOT EXISTS detail (
  note_id bigint PRIMARY KEY REFERENCES observation ON DELETE CASCADE,
  subtitle text,
  facts text[],
  files text[],
  names text[] GENERATED ALWAYS AS (file_names(files)) STORED
);
CREATE INDEX IF NOT EXISTS detail_names ON detail USING gin (names);

-- One row per note teammates can read, so that hidden notes take no place among the nearest ones. A search reads
-- every row of its index, and the notes themselves would make that slow.
CREATE EXTENSION IF NOT EXISTS vector;
CREATE TABLE IF NOT EXISTS embedding (
  note_id bigint PRIMARY KEY REFERENCES observation ON DELETE CASCADE,
  user_id text NOT NULL,
  -- Of title and narrative. Null while it waits for the model.
  vector halfvec(384),
  bits bit(384) GENERATED ALWAYS AS (binary_quantize(vector)::bit(384)) STORED
) WITH (autovacuum_vacuum_scale_factor = 0.01, autovacuum_vacuum_insert_scale_factor = 0.01);
CREATE INDEX IF NOT EXISTS embedding_bits ON embedding (user_id) INCLUDE (note_id, bits) WHERE vector IS NOT NULL;
CREATE INDEX IF NOT EXISTS embedding_waiting ON embedding (note_id) WHERE vector IS NULL;

CREATE OR REPLACE FUNCTION queue_vector() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT FROM feed WHERE id = NEW.id) THEN
    INSERT INTO embedding (note_id, user_id) VALUES (NEW.id, NEW.user_id)
    ON CONFLICT (note_id) DO UPDATE SET vector = NULL
      WHERE (OLD.title, OLD.narrative) IS DISTINCT FROM (NEW.title, NEW.narrative);
  ELSE
    DELETE FROM embedding WHERE note_id = NEW.id;
  END IF;
  RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER queue_vector AFTER INSERT OR UPDATE OF type, title, narrative, project_key, shared_at ON observation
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
  shared_at timestamptz,
  UNIQUE (user_id, doc_id)
);

-- Both views name their columns: replacing one fails when a new table column lands before display_name.
-- The three types are how claude-mem marks a note about how its author felt, or one with something sensitive in it.
-- A model writes the type, at times with more around the name.
CREATE OR REPLACE VIEW feed AS
  SELECT o.id, o.user_id, o.doc_id, o.memory_session_id, o.project, o.project_key, o.merged_into_project,
    o.type, o.title, o.narrative, o.created_at, o.shared_at, o.search, m.display_name
  FROM observation o JOIN member m USING (user_id)
  WHERE m.active AND o.shared_at IS NOT NULL AND o.type NOT LIKE ALL ('{%frustration%,%emotional_signal%,%sensitiv%}')
    AND EXISTS (SELECT 1 FROM share s WHERE s.user_id = o.user_id AND s.project_key IN (o.project_key, '*'));

-- The notes teammates can read, written since $1, of one of the types $2 and with one of the files $3. Null matches
-- every note. A path is matched from its end, as people keep a project in different places: a/b.go finds /srv/a/b.go
-- and not /srv/aa/b.go.
CREATE OR REPLACE FUNCTION filtered(timestamptz, text[], text[]) RETURNS SETOF feed LANGUAGE sql STABLE AS $$
  SELECT * FROM feed
  WHERE ($1 IS NULL OR created_at >= $1) AND ($2 IS NULL OR type = ANY ($2)) AND ($3 IS NULL OR id IN (
    -- With names alone the index has the answer. Only a folder needs a look at the whole path.
    SELECT note_id FROM detail WHERE names && file_names($3) AND (file_names($3) @> $3 OR EXISTS (
      SELECT FROM unnest(files) had, unnest($3) asked WHERE right('/' || lower(had), length(asked) + 1) = '/' || asked))))
$$;

-- Queues the notes from before there were vectors, once. No note changes meanwhile: making the trigger locked them.
INSERT INTO embedding (note_id, user_id) SELECT id, user_id FROM feed WHERE NOT EXISTS (SELECT FROM embedding);

CREATE OR REPLACE VIEW work_feed AS
  SELECT w.id, w.user_id, w.doc_id, w.project, w.project_key, w.list_name, w.fields, w.created_at, w.shared_at,
    m.display_name
  FROM work_entry w JOIN member m USING (user_id)
  WHERE m.active AND w.shared_at IS NOT NULL
    AND EXISTS (SELECT 1 FROM share s WHERE s.user_id = w.user_id AND s.project_key IN (w.project_key, '*'));
