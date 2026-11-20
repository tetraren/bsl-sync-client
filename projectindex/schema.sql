CREATE TABLE IF NOT EXISTS binding (
    id TEXT PRIMARY KEY, owner TEXT NOT NULL, root_id TEXT NOT NULL,
    revision INTEGER NOT NULL, pending_id TEXT NOT NULL DEFAULT '', pending TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE IF NOT EXISTS acknowledged (
    binding TEXT NOT NULL, path TEXT NOT NULL, size INTEGER NOT NULL,
    mtime INTEGER NOT NULL, hash TEXT NOT NULL, PRIMARY KEY(binding, path)
);
CREATE TABLE IF NOT EXISTS sync_status (binding TEXT PRIMARY KEY, body TEXT NOT NULL);
CREATE TABLE local_project (
    root_id TEXT PRIMARY KEY, generation INTEGER NOT NULL DEFAULT 0,
    complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0,1))
);
CREATE TABLE fs_observations (
    root_id TEXT NOT NULL REFERENCES local_project(root_id), path TEXT NOT NULL,
    size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL, sha256 TEXT NOT NULL,
    PRIMARY KEY (root_id, path)
) WITHOUT ROWID;
PRAGMA user_version = 1;
