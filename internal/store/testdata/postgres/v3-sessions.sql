-- PostgreSQL schema v3 as first shipped: board_sessions only, before the skill tables.
CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE events (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL, auth text NOT NULL DEFAULT '');
CREATE TABLE board_sessions (
 key_hash bytea PRIMARY KEY CHECK(octet_length(key_hash)=32),
 actor text NOT NULL, expires_at bigint NOT NULL,
 generation bigint NOT NULL CHECK(generation>0), envelope bytea NOT NULL);
CREATE INDEX board_sessions_actor_expiry ON board_sessions(actor, expires_at, key_hash);
CREATE INDEX board_sessions_expiry ON board_sessions(expires_at, key_hash);
INSERT INTO metronome_schema(version) VALUES (3);
