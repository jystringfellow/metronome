CREATE TABLE metronome_schema (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
INSERT INTO metronome_schema(version) VALUES (1);
CREATE TABLE events (seq bigint PRIMARY KEY CHECK (seq > 0), id text NOT NULL UNIQUE, type text NOT NULL, at text NOT NULL, actor text NOT NULL, data bytea NOT NULL);
ALTER TABLE events ADD COLUMN auth text NOT NULL DEFAULT '';
INSERT INTO metronome_schema(version) VALUES (2);
