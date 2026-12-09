-- PostgreSQL schema v1 as shipped: events without auth attribution.
CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE events (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL);
INSERT INTO metronome_schema(version) VALUES (1);
