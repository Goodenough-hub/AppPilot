package db

import "database/sql"

// Revisions are immutable. A tombstone retains its path and previous versions.
// Identical content is shared within one account only.
func MigrateFluxNote(db *sql.DB) error {
	_, err := db.Exec(`
 CREATE TABLE IF NOT EXISTS fluxnote_devices (
 id bigserial PRIMARY KEY, owner bigint NOT NULL REFERENCES blog_users(id),
 name text NOT NULL, digest bytea NOT NULL UNIQUE, epoch bigint NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), revoked_at timestamptz);
 ALTER TABLE fluxnote_devices ADD COLUMN IF NOT EXISTS last_seen timestamptz DEFAULT now();
 CREATE TABLE IF NOT EXISTS fluxnote_blobs (
 owner bigint NOT NULL REFERENCES blog_users(id), hash text NOT NULL, body bytea NOT NULL,
 PRIMARY KEY(owner,hash));
 CREATE TABLE IF NOT EXISTS fluxnote_versions (
 seq bigserial PRIMARY KEY, owner bigint NOT NULL REFERENCES blog_users(id),
 device bigint NOT NULL REFERENCES fluxnote_devices(id), item uuid NOT NULL,
 path text NOT NULL, hash text, created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(owner,hash) REFERENCES fluxnote_blobs(owner,hash));
 CREATE INDEX IF NOT EXISTS fluxnote_rev_idx ON fluxnote_versions(owner,item,seq DESC);
 CREATE INDEX IF NOT EXISTS fluxnote_seq_idx ON fluxnote_versions(owner, seq);
 CREATE TABLE IF NOT EXISTS fluxnote_items (
 owner bigint NOT NULL REFERENCES blog_users(id), item uuid NOT NULL,
 seq bigint NOT NULL REFERENCES fluxnote_versions(seq), active_path text,
 PRIMARY KEY(owner,item), UNIQUE(owner,active_path));
 CREATE TABLE IF NOT EXISTS fluxnote_usage (
 owner bigint PRIMARY KEY REFERENCES blog_users(id), bytes bigint NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS fluxnote_backup_runs (
 id bigserial PRIMARY KEY, owner bigint NOT NULL REFERENCES blog_users(id),
 day date NOT NULL, bytes bigint NOT NULL, items int NOT NULL, digest text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(owner,day));
 INSERT INTO fluxnote_usage(owner,bytes)
 SELECT owner,SUM(octet_length(body)) FROM fluxnote_blobs GROUP BY owner
 ON CONFLICT(owner) DO NOTHING;
 `)
	return err
}
