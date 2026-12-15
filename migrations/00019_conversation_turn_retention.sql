-- +goose Up
-- +goose StatementBegin

-- A conversation turn keeps its reply until delivery so a crash can replay it.
-- Once delivered, the outbound text is no longer needed. The trigger enforces
-- that invariant for every writer, including the backfill below and a future
-- maintenance repair, rather than relying on one query remembering to do it.
CREATE OR REPLACE FUNCTION clear_delivered_conversation_turn_reply()
RETURNS trigger AS $$
BEGIN
    IF NEW.delivered_at IS NOT NULL THEN
        NEW.reply_text := '';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_conversation_turns_clear_delivered_reply
    BEFORE INSERT OR UPDATE ON conversation_turns
    FOR EACH ROW
    EXECUTE FUNCTION clear_delivered_conversation_turn_reply();

-- Rows delivered before this rule existed still carry their outbound text.
UPDATE conversation_turns SET reply_text = '' WHERE delivered_at IS NOT NULL;

-- Retention deletes delivered rows after 24 hours. The partial index matches
-- that predicate and leaves undelivered markers out of the index.
CREATE INDEX idx_conversation_turns_delivered
    ON conversation_turns (delivered_at)
    WHERE delivered_at IS NOT NULL;

-- Re-assert least privilege: the application reads, inserts and updates turns,
-- but retention runs under a separate maintenance role that has DELETE.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;
    REVOKE ALL ON conversation_turns FROM sahayak_app;
    GRANT SELECT, INSERT, UPDATE ON conversation_turns TO sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants to sahayak_app skipped: insufficient privileges';
END;
$$;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS idx_conversation_turns_delivered;
DROP TRIGGER IF EXISTS trg_conversation_turns_clear_delivered_reply ON conversation_turns;
DROP FUNCTION IF EXISTS clear_delivered_conversation_turn_reply();

-- Reply text cleared by Up cannot be restored. Down restores the schema and
-- leaves the SELECT/INSERT/UPDATE grants from 00014 in place, because the
-- application never had DELETE on this table.

-- +goose StatementEnd
