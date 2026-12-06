-- +goose Up
-- +goose StatementBegin

-- One row per request ID that reached the safety check. The engine inserts
-- before the check, in the same transaction as the conversation state change.
-- Rows are operational only: they feed rapid-repeat detection for 10 minutes.
CREATE TABLE booking_requests (
    user_id    uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    request_id text NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, request_id)
);

CREATE INDEX idx_booking_requests_user_created
    ON booking_requests (user_id, created_at DESC);

-- The app only inserts and counts these rows. It never updates or deletes
-- individual rows.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'sahayak_app') THEN
        RAISE NOTICE 'sahayak_app role does not exist; skipping grants.';
        RETURN;
    END IF;
    GRANT SELECT, INSERT ON booking_requests TO sahayak_app;
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'grants to sahayak_app skipped: insufficient privileges';
END;
$$;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS booking_requests;

-- +goose StatementEnd
