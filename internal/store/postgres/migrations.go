package postgres

// migrations are applied in order, each in its own transaction, and recorded
// in kojo_migrations. Never edit one that was released: add a new one.
var migrations = []string{
	// 1: the whole v1 schema.
	`
CREATE TABLE requests (
    id          text PRIMARY KEY,
    dedupe_key  text UNIQUE,
    body        jsonb NOT NULL,
    created_at  timestamptz NOT NULL
);

CREATE TABLE sessions (
    id               text PRIMARY KEY,
    request_id       text NOT NULL REFERENCES requests(id),
    status           text NOT NULL,
    repo             text NOT NULL DEFAULT '',
    surface          text NOT NULL DEFAULT '',
    trigger          text NOT NULL DEFAULT '',
    title            text NOT NULL DEFAULT '',
    actor            text NOT NULL DEFAULT '',
    cost_usd         double precision NOT NULL DEFAULT 0,
    tokens_in        bigint NOT NULL DEFAULT 0,
    tokens_out       bigint NOT NULL DEFAULT 0,
    revisions        jsonb,
    skill_shas       jsonb,
    sandboxes        jsonb,
    result           jsonb,
    error            text NOT NULL DEFAULT '',
    checkpoint       jsonb,
    attempts         integer NOT NULL DEFAULT 0,
    run_after        timestamptz NOT NULL,
    locked_by        text NOT NULL DEFAULT '',
    locked_until     timestamptz,
    cancel_requested boolean NOT NULL DEFAULT false,
    created_at       timestamptz NOT NULL,
    started_at       timestamptz,
    ended_at         timestamptz,
    updated_at       timestamptz NOT NULL
);
-- The queue: workers claim with FOR UPDATE SKIP LOCKED over these.
CREATE INDEX sessions_queued ON sessions (run_after, id) WHERE status = 'queued';
CREATE INDEX sessions_running ON sessions (locked_until) WHERE status = 'running';
CREATE INDEX sessions_repo ON sessions (repo, id DESC);
CREATE INDEX sessions_status ON sessions (status, id DESC);

CREATE TABLE steps (
    id          text PRIMARY KEY,
    session_id  text NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    seq         integer NOT NULL,
    parent_id   text NOT NULL DEFAULT '',
    kind        text NOT NULL,
    name        text NOT NULL DEFAULT '',
    status      text NOT NULL DEFAULT '',
    input       jsonb,
    output      jsonb,
    error       text NOT NULL DEFAULT '',
    model       text NOT NULL DEFAULT '',
    tokens_in   bigint NOT NULL DEFAULT 0,
    tokens_out  bigint NOT NULL DEFAULT 0,
    cost_usd    double precision NOT NULL DEFAULT 0,
    started_at  timestamptz NOT NULL,
    ended_at    timestamptz,
    UNIQUE (session_id, seq)
);
CREATE INDEX steps_started ON steps (started_at) WHERE cost_usd > 0;

CREATE TABLE audit_log (
    id          text PRIMARY KEY,
    at          timestamptz NOT NULL,
    actor       text NOT NULL DEFAULT '',
    session_id  text NOT NULL DEFAULT '',
    action      text NOT NULL,
    target      text NOT NULL DEFAULT '',
    detail      jsonb
);
CREATE INDEX audit_session ON audit_log (session_id, id DESC) WHERE session_id <> '';
CREATE INDEX audit_action ON audit_log (action text_pattern_ops, id DESC);

-- The audit log is append-only: the database refuses to rewrite it.
CREATE FUNCTION kojo_audit_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'audit_log is append-only';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER audit_log_append_only BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION kojo_audit_append_only();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION kojo_audit_append_only();

CREATE TABLE config_revisions (
    id          text PRIMARY KEY,
    scope       text NOT NULL,
    object      text NOT NULL,
    content     jsonb NOT NULL,
    author      text NOT NULL DEFAULT '',
    parent_id   text NOT NULL DEFAULT '',
    message     text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL
);
CREATE INDEX config_revisions_object ON config_revisions (scope, object, id DESC);

-- The active pointer of each object. Rollback moves it; nothing is deleted.
CREATE TABLE config_active (
    scope        text NOT NULL,
    object       text NOT NULL,
    revision_id  text NOT NULL REFERENCES config_revisions(id),
    PRIMARY KEY (scope, object)
);

CREATE TABLE skill_drafts (
    id             text PRIMARY KEY,
    scope          text NOT NULL,
    name           text NOT NULL,
    base_revision  text NOT NULL DEFAULT '',
    base_sha       text NOT NULL DEFAULT '',
    files          jsonb NOT NULL,
    author         text NOT NULL DEFAULT '',
    version        integer NOT NULL DEFAULT 1,
    tests          jsonb,
    eval_run_id    text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL
);

CREATE TABLE skill_index (
    repo         text NOT NULL,
    name         text NOT NULL,
    layer        text NOT NULL,
    revision     text NOT NULL DEFAULT '',
    sha          text NOT NULL DEFAULT '',
    description  text NOT NULL DEFAULT '',
    overrides    jsonb,
    updated_at   timestamptz NOT NULL,
    PRIMARY KEY (repo, name)
);

CREATE TABLE memories (
    id          text PRIMARY KEY,
    repo        text NOT NULL DEFAULT '',
    topic       text NOT NULL DEFAULT '',
    source      text NOT NULL DEFAULT '',
    content     text NOT NULL,
    created_at  timestamptz NOT NULL,
    tsv         tsvector GENERATED ALWAYS AS (to_tsvector('simple', topic || ' ' || content)) STORED
);
CREATE INDEX memories_repo ON memories (repo, id DESC);
CREATE INDEX memories_tsv ON memories USING gin (tsv);

CREATE TABLE eval_runs (
    id          text PRIMARY KEY,
    skill       text NOT NULL,
    body        jsonb NOT NULL,
    started_at  timestamptz NOT NULL
);
CREATE INDEX eval_runs_skill ON eval_runs (skill, id DESC);

CREATE TABLE users (
    subject     text PRIMARY KEY,
    email       text NOT NULL DEFAULT '',
    name        text NOT NULL DEFAULT '',
    last_seen   timestamptz NOT NULL,
    created_at  timestamptz NOT NULL
);

CREATE TABLE approvals (
    id          text PRIMARY KEY,
    session_id  text NOT NULL,
    status      text NOT NULL,
    body        jsonb NOT NULL,
    created_at  timestamptz NOT NULL
);

CREATE TABLE schedule_state (
    key           text PRIMARY KEY,
    last_run      timestamptz,
    last_session  text NOT NULL DEFAULT ''
);
`,
	// 2: per-person memory, lessons learned from reviews, and what became
	// of the pull requests sessions opened.
	`
-- person is empty for team memory, and the owner's key otherwise. skill and
-- url say what a memory is about and where it was learned.
ALTER TABLE memories ADD COLUMN person text NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN skill  text NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN url    text NOT NULL DEFAULT '';
CREATE INDEX memories_person ON memories (person, id DESC) WHERE person <> '';
CREATE INDEX memories_skill ON memories (repo, skill, id DESC) WHERE skill <> '';

CREATE TABLE pull_requests (
    repo          text NOT NULL,
    number        integer NOT NULL,
    session_id    text NOT NULL DEFAULT '',
    skill         text NOT NULL DEFAULT '',
    skills        jsonb,
    branch        text NOT NULL DEFAULT '',
    url           text NOT NULL DEFAULT '',
    state         text NOT NULL DEFAULT 'open',
    human_edited  boolean NOT NULL DEFAULT false,
    opened_at     timestamptz NOT NULL,
    closed_at     timestamptz,
    updated_at    timestamptz NOT NULL,
    PRIMARY KEY (repo, number)
);
CREATE INDEX pull_requests_opened ON pull_requests (opened_at DESC);

-- The pull requests of sessions that ran before this table existed. Which
-- skill produced them is not known.
INSERT INTO pull_requests (repo, number, session_id, branch, url, state, opened_at, closed_at, updated_at)
SELECT repo, (result->>'pr_number')::integer, id, coalesce(result->>'branch', ''), coalesce(result->>'pr_url', ''),
       CASE WHEN result->>'outcome' = 'merged' THEN 'merged' ELSE 'open' END,
       coalesce(ended_at, updated_at),
       CASE WHEN result->>'outcome' = 'merged' THEN coalesce(ended_at, updated_at) END,
       updated_at
FROM sessions
WHERE repo <> '' AND result->>'pr_number' ~ '^[1-9][0-9]{0,8}$'
ON CONFLICT DO NOTHING;
`,
	// 3: the proposals kōjō makes for its own skills.
	`
-- A proposal outlives its draft: it is the record of what was proposed,
-- how it measured and what a person decided.
CREATE TABLE skill_proposals (
    id          text PRIMARY KEY,
    scope       text NOT NULL,
    skill       text NOT NULL,
    status      text NOT NULL,
    version     integer NOT NULL DEFAULT 1,
    body        jsonb NOT NULL,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL
);
CREATE INDEX skill_proposals_skill ON skill_proposals (scope, skill, id DESC);
-- One open proposal per skill and scope.
CREATE UNIQUE INDEX skill_proposals_open ON skill_proposals (scope, skill)
    WHERE status IN ('proposing', 'evaluating', 'ready');

-- Set on a draft kōjō wrote itself.
ALTER TABLE skill_drafts ADD COLUMN proposal_id text NOT NULL DEFAULT '';
`,
	// 4: what people tell a session while it works.
	`
-- seq orders a session's messages from 1. status is pending until a model
-- of the session reads the message, then delivered; unread when the
-- session's work ended first. body holds the rest of store.SessionMessage.
CREATE TABLE session_messages (
    id            text PRIMARY KEY,
    session_id    text NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    seq           integer NOT NULL,
    status        text NOT NULL DEFAULT 'pending',
    delivered_to  text NOT NULL DEFAULT '',
    dedupe_key    text UNIQUE,
    body          jsonb NOT NULL,
    created_at    timestamptz NOT NULL,
    delivered_at  timestamptz,
    UNIQUE (session_id, seq)
);
CREATE INDEX session_messages_pending ON session_messages (session_id, seq) WHERE status = 'pending';
`,
	// 5: campaigns, one task run across many repositories.
	`
-- body holds store.Campaign; status is copied out of it for listings.
CREATE TABLE campaigns (
    id          text PRIMARY KEY,
    status      text NOT NULL,
    body        jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX campaigns_status ON campaigns (status, id DESC);
-- The feeder lists a campaign's sessions on every pass.
CREATE INDEX requests_campaign ON requests ((body->>'campaign'));
`,
	// 6: everyone who wrote a skill draft.
	`
-- store.SkillDraft.Editors, a JSON array of actors. NULL on a draft saved
-- before it, which has only its author to go by.
ALTER TABLE skill_drafts ADD COLUMN editors jsonb;
`,
	// 7: who asked for each session, for limits per person.
	`
-- store.Request.Person. '' is no person: sessions from events, schedules,
-- alerts and before this migration count against no one. NOT NULL, because
-- NOT (person = ANY(...)) on NULL would hold every session without one.
ALTER TABLE sessions ADD COLUMN person text NOT NULL DEFAULT '';
CREATE INDEX sessions_person ON sessions (person, id DESC) WHERE person <> '';
`,
	// 8: knowledge kept current (flags, curator proposals, memory kinds).
	`
-- 8: knowledge kept current (flags, curator proposals, memory kinds).
ALTER TABLE memories ADD COLUMN kind          text NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN server        text NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN retired_at    timestamptz;
ALTER TABLE memories ADD COLUMN superseded_by text NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN reviewed_at   timestamptz;
ALTER TABLE memories ADD COLUMN origins       jsonb;
UPDATE memories SET kind = 'lesson' WHERE source LIKE 'review:%';
-- One live note per scope and server.
CREATE UNIQUE INDEX memories_source_note ON memories (repo, server)
    WHERE kind = 'source' AND retired_at IS NULL AND person = '';

CREATE TABLE knowledge_flags (
    id          text PRIMARY KEY,
    repo        text NOT NULL DEFAULT '',
    skill       text NOT NULL DEFAULT '',
    status      text NOT NULL,
    created_at  timestamptz NOT NULL,
    body        jsonb NOT NULL
);
CREATE INDEX knowledge_flags_repo  ON knowledge_flags (repo, status, id DESC);
CREATE INDEX knowledge_flags_scope ON knowledge_flags ((body->>'scope'), status, id DESC);

CREATE TABLE knowledge_proposals (
    id          text PRIMARY KEY,
    scope       text NOT NULL,
    status      text NOT NULL,
    version     integer NOT NULL DEFAULT 1,
    body        jsonb NOT NULL,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL
);
CREATE INDEX knowledge_proposals_scope ON knowledge_proposals (scope, id DESC);
-- One open proposal per scope.
CREATE UNIQUE INDEX knowledge_proposals_open ON knowledge_proposals (scope)
    WHERE status IN ('proposing', 'ready', 'approved');
`,
	// 9: what OAuth sign-ins to MCP servers gave kōjō.
	`
-- One login per scope and server. body holds store.MCPLogin but for its
-- sealed parts; status and key_id are copied out of it. sealed holds the
-- tokens and a dynamic registration's client secret, pending what a Connect
-- not yet finished needs, both encrypted with a key derived from
-- secrets.key: never anything in clear.
CREATE TABLE mcp_logins (
    scope       text NOT NULL,
    server      text NOT NULL,
    status      text NOT NULL,
    key_id      text NOT NULL DEFAULT '',
    body        jsonb NOT NULL,
    sealed      bytea,
    pending     bytea,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, server)
);
`,
}

// vectorMigration adds the pgvector column of team memory. It is applied
// outside the numbered migrations because the extension may be missing: then
// memory search falls back to full-text search and kojo doctor says so.
const vectorMigration = `
CREATE EXTENSION IF NOT EXISTS vector;
ALTER TABLE memories ADD COLUMN IF NOT EXISTS embedding vector;
`
