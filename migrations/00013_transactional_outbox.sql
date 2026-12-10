-- +goose Up
-- +goose StatementBegin

-- The inbox and the outbox are written in one transaction by the webhook.
-- A processed message therefore always has a durable unit of work, and a
-- retry of the same WhatsApp message ID is a duplicate only after both rows
-- committed. This is the fix for ADR-025.
CREATE TABLE message_outbox (
    id           bigserial PRIMARY KEY,
    dedup_key    text NOT NULL UNIQUE,
    task_type    text NOT NULL,
    payload      jsonb NOT NULL,
    status       text NOT NULL DEFAULT 'pending'
                 CHECK (status IN ('pending', 'sending', 'sent', 'dead')),
    attempts     integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    available_at timestamptz NOT NULL DEFAULT now(),
    last_error   text,
    created_at   timestamptz NOT NULL DEFAULT now(),
    sent_at      timestamptz
);

CREATE INDEX idx_message_outbox_due
    ON message_outbox (available_at)
    WHERE status IN ('pending', 'sending');

CREATE INDEX idx_message_outbox_created
    ON message_outbox (created_at);

-- One guard row per worker job. The key is the WhatsApp message ID (or the
-- apology key), never the phone number. The guard is the database-backed
-- idempotency boundary: asynq may deliver a job more than once, but only one
-- worker can hold a live 'running' row.
CREATE TABLE worker_jobs (
    job_key     text PRIMARY KEY,
    state       text NOT NULL
                CHECK (state IN ('running', 'retry', 'done', 'failed')),
    attempts    integer NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    last_error  text,
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_worker_jobs_state ON worker_jobs (state, started_at);

-- processed_messages is now an append-only inbox. The old Deduper protocol
-- used Abort (DELETE) to release a claim; the outbox makes that unnecessary.
-- Reject mutations for every role, not only sahayak_app, so a later code
-- change cannot accidentally resurrect the delete path.
CREATE OR REPLACE FUNCTION reject_processed_message_mutation()
RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'processed_messages is append-only: % is not permitted', TG_OP
        USING ERRCODE = 'insufficient_privilege';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_processed_messages_no_update
    BEFORE UPDATE ON processed_messages
    FOR EACH ROW
    EXECUTE FUNCTION reject_processed_message_mutation();

CREATE TRIGGER trg_processed_messages_no_delete
    BEFORE DELETE ON processed_messages
    FOR EACH ROW
    EXECUTE FUNCTION reject_processed_message_mutation();

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;

    -- The app may no longer mutate the inbox.
    REVOKE UPDATE, DELETE ON processed_messages FROM sahayak_app;

    -- The relay claims, retries and marks outbox rows; retention may delete
    -- old delivered rows. The worker claims and completes guard rows.
    GRANT SELECT, INSERT, UPDATE, DELETE ON message_outbox TO sahayak_app;
    GRANT SELECT, INSERT, UPDATE, DELETE ON worker_jobs TO sahayak_app;
    GRANT USAGE, SELECT ON SEQUENCE message_outbox_id_seq TO sahayak_app;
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
    GRANT UPDATE, DELETE ON processed_messages TO sahayak_app;
    REVOKE ALL ON message_outbox FROM sahayak_app;
    REVOKE ALL ON worker_jobs FROM sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants rollback skipped: insufficient privileges';
END;
$$;

DROP TRIGGER IF EXISTS trg_processed_messages_no_delete ON processed_messages;
DROP TRIGGER IF EXISTS trg_processed_messages_no_update ON processed_messages;
DROP FUNCTION IF EXISTS reject_processed_message_mutation();

DROP TABLE IF EXISTS worker_jobs;
DROP TABLE IF EXISTS message_outbox;

-- +goose StatementEnd
