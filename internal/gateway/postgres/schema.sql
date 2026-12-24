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
CREATE INDEX IF NOT EXISTS observation_recent ON observation (project_key, created_at DESC) WHERE shared_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS observation_member_recent ON observation (user_id, created_at DESC) WHERE shared_at IS NOT NULL;
-- A remap finds notes by project, by session or by both.
CREATE INDEX IF NOT EXISTS observation_project_session ON observation (user_id, project, memory_session_id);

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
CREATE OR REPLACE VIEW feed AS
  SELECT o.id, o.user_id, o.doc_id, o.memory_session_id, o.project, o.project_key, o.merged_into_project,
    o.type, o.title, o.narrative, o.created_at, o.shared_at, o.search, m.display_name
  FROM observation o JOIN member m USING (user_id)
  WHERE m.active AND o.shared_at IS NOT NULL
    AND EXISTS (SELECT 1 FROM share s WHERE s.user_id = o.user_id AND s.project_key IN (o.project_key, '*'));

CREATE OR REPLACE VIEW work_feed AS
  SELECT w.id, w.user_id, w.doc_id, w.project, w.project_key, w.list_name, w.fields, w.created_at, w.shared_at,
    m.display_name
  FROM work_entry w JOIN member m USING (user_id)
  WHERE m.active AND w.shared_at IS NOT NULL
    AND EXISTS (SELECT 1 FROM share s WHERE s.user_id = w.user_id AND s.project_key IN (w.project_key, '*'));
