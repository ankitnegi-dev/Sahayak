-- +goose Up
-- +goose StatementBegin

-- One row per parent who sent voice notes the transcriber could not use.
-- Attempts reset after a usable transcript or after the third failure. The row
-- never stores audio or a transcript.
CREATE TABLE voice_attempts (
    user_id    uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    attempts   integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    updated_at timestamptz NOT NULL DEFAULT now()
);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;
    GRANT SELECT, INSERT, UPDATE ON voice_attempts TO sahayak_app;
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
    REVOKE ALL ON voice_attempts FROM sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants rollback skipped: insufficient privileges';
END;
$$;

DROP TABLE IF EXISTS voice_attempts;

-- +goose StatementEnd
