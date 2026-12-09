-- PostgreSQL schema v3 with board_sessions and the skill tables.
CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE events (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL, auth text NOT NULL DEFAULT '');
CREATE TABLE board_sessions (
 key_hash bytea PRIMARY KEY CHECK(octet_length(key_hash)=32),
 actor text NOT NULL, expires_at bigint NOT NULL,
 generation bigint NOT NULL CHECK(generation>0), envelope bytea NOT NULL);
CREATE INDEX board_sessions_actor_expiry ON board_sessions(actor, expires_at, key_hash);
CREATE INDEX board_sessions_expiry ON board_sessions(expires_at, key_hash);
CREATE TABLE skill_blobs (digest text PRIMARY KEY, archive bytea NOT NULL, archive_sha256 text NOT NULL, size bigint NOT NULL, script_bearing boolean NOT NULL, created_at text NOT NULL);
CREATE TABLE skill_verified_pins (source_url text NOT NULL, path text NOT NULL, commit_sha text NOT NULL, digest text NOT NULL REFERENCES skill_blobs(digest), verified_at text NOT NULL, PRIMARY KEY(source_url,path,commit_sha,digest));
INSERT INTO metronome_schema(version) VALUES (3);
