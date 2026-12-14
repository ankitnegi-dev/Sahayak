-- +goose Up
-- +goose StatementBegin

-- One row per verified sender number with failed approval-code attempts. The
-- row is a rate limiter, not an identity and not a decision: it never grants
-- access, and deleting it only shortens the cooldown.
CREATE TABLE approval_attempts (
    phone             text PRIMARY KEY,
    failures          integer NOT NULL DEFAULT 0 CHECK (failures >= 0),
    window_started_at timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL DEFAULT now()
);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;
    GRANT SELECT, INSERT, UPDATE ON approval_attempts TO sahayak_app;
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
    REVOKE ALL ON approval_attempts FROM sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants rollback skipped: insufficient privileges';
END;
$$;

DROP TABLE IF EXISTS approval_attempts;

-- +goose StatementEnd
