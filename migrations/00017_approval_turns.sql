-- +goose Up
-- +goose StatementBegin

-- One row per child approval message that committed a decision. The row is
-- written in the same transaction as the approval status change, so a worker
-- that dies after the commit can send the stored answer instead of deciding a
-- second time. It also records delivery so a redelivery cannot send twice.
CREATE TABLE approval_turns (
    message_id   text PRIMARY KEY,
    status       text NOT NULL,
    delivered_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now()
);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;
    GRANT SELECT, INSERT, UPDATE ON approval_turns TO sahayak_app;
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
    REVOKE ALL ON approval_turns FROM sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants rollback skipped: insufficient privileges';
END;
$$;

DROP TABLE IF EXISTS approval_turns;

-- +goose StatementEnd
