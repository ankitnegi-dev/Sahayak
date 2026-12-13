-- +goose Up
-- +goose StatementBegin

-- One row per inbound WhatsApp message ID that reached the conversation
-- engine. The row is inserted and updated in the same transaction as the
-- conversation state change, so a committed turn always has a durable reply.
-- A worker that dies after the commit can replay this reply instead of running
-- the conversation again. Phase 9 retention will delete old delivered rows.
CREATE TABLE conversation_turns (
    message_id   text PRIMARY KEY,
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    reply_text   text NOT NULL DEFAULT '',
    delivered_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_conversation_turns_created
    ON conversation_turns (created_at);

-- The app inserts the turn, fills in the reply, and marks it delivered. It
-- never needs DELETE; retention is a Phase 9 operator task.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;
    GRANT SELECT, INSERT, UPDATE ON conversation_turns TO sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants to sahayak_app skipped: insufficient privileges';
END;
$$;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RETURN;
    END IF;
    REVOKE ALL ON conversation_turns FROM sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants rollback skipped: insufficient privileges';
END;
$$;

DROP TABLE IF EXISTS conversation_turns;

-- +goose StatementEnd
