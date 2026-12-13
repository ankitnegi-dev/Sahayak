-- +goose Up
-- +goose StatementBegin

-- One row per unknown WhatsApp number that received the polite reply. The row
-- is a rate limiter, not an identity: it never grants access and it is safe to
-- delete when the number is seeded later.
CREATE TABLE unknown_senders (
    phone           text PRIMARY KEY,
    last_replied_at timestamptz NOT NULL
);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;
    GRANT SELECT, INSERT, UPDATE ON unknown_senders TO sahayak_app;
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
    REVOKE ALL ON unknown_senders FROM sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants rollback skipped: insufficient privileges';
END;
$$;

DROP TABLE IF EXISTS unknown_senders;

-- +goose StatementEnd
