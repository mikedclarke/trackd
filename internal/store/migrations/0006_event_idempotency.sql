-- An idempotency key on an append, an issue update or a comment edit is kept
-- on the audit event the write records. The event is the proof the write
-- happened, so a repeat carrying the same key finds it and writes nothing.
ALTER TABLE events ADD COLUMN idempotency_key TEXT;
CREATE UNIQUE INDEX idx_events_idem ON events (idempotency_key) WHERE idempotency_key IS NOT NULL;
