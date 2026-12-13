-- A third token role, read-only. SQLite cannot alter a CHECK constraint, so
-- the tokens table is rebuilt: create, copy, drop, rename. The runner holds
-- foreign_keys OFF around this file and runs foreign_key_check before commit,
-- so every web session still points at its token afterwards.
CREATE TABLE tokens_new (
    id           INTEGER PRIMARY KEY,
    name         TEXT NOT NULL UNIQUE,
    hash         TEXT NOT NULL,
    role         TEXT NOT NULL CHECK (role IN ('admin', 'agent', 'read-only')),
    created_at   TEXT NOT NULL,
    last_used_at TEXT,
    revoked_at   TEXT
);

INSERT INTO tokens_new (id, name, hash, role, created_at, last_used_at, revoked_at)
SELECT id, name, hash, role, created_at, last_used_at, revoked_at FROM tokens;

DROP TABLE tokens;
ALTER TABLE tokens_new RENAME TO tokens;
