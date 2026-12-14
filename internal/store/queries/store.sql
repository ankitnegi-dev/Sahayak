-- name: UpsertUser :one
INSERT INTO users (phone, role, language)
VALUES ($1, $2, $3)
ON CONFLICT (phone) DO UPDATE
SET role = EXCLUDED.role,
    language = EXCLUDED.language,
    updated_at = now()
RETURNING id, phone, role, language, created_at, updated_at;

-- name: IncrementVoiceAttempts :one
INSERT INTO voice_attempts (user_id, attempts, updated_at)
VALUES ($1, 1, $2)
ON CONFLICT (user_id) DO UPDATE
SET attempts = voice_attempts.attempts + 1,
    updated_at = EXCLUDED.updated_at
RETURNING attempts;

-- name: ResetVoiceAttempts :exec
UPDATE voice_attempts
SET attempts = 0,
    updated_at = $2
WHERE user_id = $1;

-- name: ClaimUnknownSenderReply :one
INSERT INTO unknown_senders (phone, last_replied_at)
VALUES ($1, $2)
ON CONFLICT (phone) DO UPDATE
SET last_replied_at = EXCLUDED.last_replied_at
WHERE unknown_senders.last_replied_at <= $3
RETURNING phone;

-- name: ReleaseUnknownSenderReply :exec
UPDATE unknown_senders
SET last_replied_at = $2
WHERE phone = $1;

-- name: GetOrCreateUserByPhone :one
INSERT INTO users (phone, role, language)
VALUES ($1, $2, $3)
ON CONFLICT (phone) DO UPDATE SET phone = EXCLUDED.phone
RETURNING id, phone, role, language, created_at, updated_at;

-- name: GetUser :one
SELECT id, phone, role, language, created_at, updated_at
FROM users
WHERE id = $1;

-- name: GetUserByPhone :one
SELECT id, phone, role, language, created_at, updated_at
FROM users
WHERE phone = $1;

-- name: ListSavedPlaces :many
SELECT id, user_id, label, address, lat, lng, created_at, updated_at
FROM saved_places
WHERE user_id = $1
ORDER BY lower(label);

-- name: GetSavedPlaceByLabel :one
SELECT id, user_id, label, address, lat, lng, created_at, updated_at
FROM saved_places
WHERE user_id = $1 AND lower(label) = lower($2);

-- name: UpsertSavedPlace :one
INSERT INTO saved_places (user_id, label, address, lat, lng)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (user_id, lower(label)) DO UPDATE
SET address = EXCLUDED.address,
    lat = EXCLUDED.lat,
    lng = EXCLUDED.lng,
    updated_at = now()
RETURNING id, user_id, label, address, lat, lng, created_at, updated_at;

-- name: GetLimits :one
SELECT user_id, per_ride_cap_paise, daily_cap_paise, allowed_hours_start, allowed_hours_end, kill_switch, updated_at
FROM limits
WHERE user_id = $1;

-- name: UpsertLimits :one
INSERT INTO limits (user_id, per_ride_cap_paise, daily_cap_paise, allowed_hours_start, allowed_hours_end, kill_switch)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (user_id) DO UPDATE
SET per_ride_cap_paise = EXCLUDED.per_ride_cap_paise,
    daily_cap_paise = EXCLUDED.daily_cap_paise,
    allowed_hours_start = EXCLUDED.allowed_hours_start,
    allowed_hours_end = EXCLUDED.allowed_hours_end,
    kill_switch = EXCLUDED.kill_switch,
    updated_at = now()
RETURNING user_id, per_ride_cap_paise, daily_cap_paise, allowed_hours_start, allowed_hours_end, kill_switch, updated_at;

-- name: SetKillSwitch :execrows
INSERT INTO limits (user_id, per_ride_cap_paise, daily_cap_paise, allowed_hours_start, allowed_hours_end, kill_switch)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (user_id) DO UPDATE
SET kill_switch = EXCLUDED.kill_switch,
    updated_at = now();

-- name: GetConversation :one
SELECT user_id, state, context, updated_at
FROM conversations
WHERE user_id = $1;

-- name: UpsertConversation :one
INSERT INTO conversations (user_id, state, context)
VALUES ($1, $2, $3)
ON CONFLICT (user_id) DO UPDATE
SET state = EXCLUDED.state,
    context = EXCLUDED.context,
    updated_at = now()
RETURNING user_id, state, context, updated_at;

-- name: CreateOrder :one
INSERT INTO orders (user_id, type, status, pickup, drop_location, amount_paise, provider, provider_ref, idempotency_key)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (idempotency_key) DO NOTHING
RETURNING id, user_id, type, status, pickup, drop_location, amount_paise, provider, provider_ref, idempotency_key, created_at, updated_at;

-- name: GetOrder :one
SELECT id, user_id, type, status, pickup, drop_location, amount_paise, provider, provider_ref, idempotency_key, created_at, updated_at
FROM orders
WHERE id = $1;

-- name: GetOrderByUserAndIdempotencyKey :one
SELECT id, user_id, type, status, pickup, drop_location, amount_paise, provider, provider_ref, idempotency_key, created_at, updated_at
FROM orders
WHERE user_id = $1 AND idempotency_key = $2;

-- name: UpdateOrderStatus :exec
UPDATE orders
SET status = $2, updated_at = now()
WHERE id = $1;

-- name: ListOrdersByUser :many
SELECT id, user_id, type, status, pickup, drop_location, amount_paise, provider, provider_ref, idempotency_key, created_at, updated_at
FROM orders
WHERE user_id = $1
ORDER BY created_at DESC
LIMIT $2 OFFSET $3;

-- name: SumTodaySpend :one
-- $2 is the start of the IST day (passed by the caller).
SELECT COALESCE(SUM(amount_paise), 0)::bigint AS total
FROM orders
WHERE user_id = $1
  AND status NOT IN ('cancelled', 'failed')
  AND created_at >= $2;

-- name: CountTodayBookings :one
-- Counts non-cancelled, non-failed orders created since the start of the IST day.
SELECT count(*)::bigint AS total
FROM orders
WHERE user_id = $1
  AND status NOT IN ('cancelled', 'failed')
  AND created_at >= $2;

-- name: RecordBookingRequest :exec
-- Records that a request ID reached the safety check. Idempotent: a correction
-- or a re-check of the same request does not create another row.
INSERT INTO booking_requests (user_id, request_id, created_at)
VALUES ($1, $2, $3)
ON CONFLICT (user_id, request_id) DO NOTHING;

-- name: CountOtherBookingRequests :one
-- Counts distinct request IDs that reached the safety check at or after the
-- cutoff, excluding the request currently being checked. This is the single
-- definition used by rapid_bookings.
SELECT count(*)::bigint AS total
FROM booking_requests
WHERE user_id = $1
  AND created_at >= $2
  AND request_id <> $3;

-- name: AppendAudit :one
INSERT INTO audit_log (actor, action, entity_type, entity_id, details)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, actor, action, entity_type, entity_id, details, created_at;

-- name: LinkFamily :one
INSERT INTO family_links (child_id, parent_id, status)
VALUES ($1, $2, $3)
ON CONFLICT (child_id, parent_id) DO UPDATE
SET status = EXCLUDED.status, updated_at = now()
RETURNING id, child_id, parent_id, status, created_at, updated_at;

-- name: ListFamilyLinks :many
SELECT id, child_id, parent_id, status, created_at, updated_at
FROM family_links
WHERE child_id = $1 OR parent_id = $1
ORDER BY created_at DESC;

-- name: MarkMessageSeen :execrows
INSERT INTO processed_messages (wa_message_id)
VALUES ($1)
ON CONFLICT (wa_message_id) DO NOTHING;

-- name: CreateApproval :one
INSERT INTO approvals (user_id, child_id, order_snapshot, reason, short_code, created_at, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, user_id, child_id, order_snapshot, reason, status, short_code, created_at, expires_at, decided_at;

-- name: InsertApprovalTurn :exec
INSERT INTO approval_turns (message_id, status, created_at)
VALUES ($1, $2, $3);

-- name: GetApprovalTurn :one
SELECT message_id, status, delivered_at, created_at
FROM approval_turns
WHERE message_id = $1;

-- name: MarkApprovalTurnDelivered :execrows
UPDATE approval_turns
SET delivered_at = $2
WHERE message_id = $1 AND delivered_at IS NULL;

-- name: GetApprovalAttempts :one
SELECT phone, failures, window_started_at, updated_at
FROM approval_attempts
WHERE phone = $1;

-- name: RecordApprovalFailure :one
INSERT INTO approval_attempts (phone, failures, window_started_at, updated_at)
VALUES ($1, 1, $2, $2)
ON CONFLICT (phone) DO UPDATE
SET failures = CASE
        WHEN approval_attempts.window_started_at <= $3 THEN 1
        ELSE approval_attempts.failures + 1
    END,
    window_started_at = CASE
        WHEN approval_attempts.window_started_at <= $3 THEN $2
        ELSE approval_attempts.window_started_at
    END,
    updated_at = $2
RETURNING failures;

-- name: ResetApprovalAttempts :exec
UPDATE approval_attempts
SET failures = 0, updated_at = $2
WHERE phone = $1;

-- name: GetApprovalByCode :one
SELECT id, user_id, child_id, order_snapshot, reason, status, short_code, created_at, expires_at, decided_at
FROM approvals
WHERE short_code = $1;

-- name: GetApproval :one
SELECT id, user_id, child_id, order_snapshot, reason, status, short_code, created_at, expires_at, decided_at
FROM approvals
WHERE id = $1;

-- name: UpdateApprovalStatus :execrows
UPDATE approvals
SET status = $2, decided_at = now()
WHERE id = $1 AND status = 'pending';

-- name: VoidApproval :execrows
UPDATE approvals
SET status = 'void', decided_at = now()
WHERE id = $1 AND status IN ('pending', 'approved');

-- name: ExpireStaleApprovals :exec
UPDATE approvals
SET status = 'expired', decided_at = now()
WHERE status = 'pending' AND expires_at < now();

-- name: ListPendingApprovalsForChild :many
SELECT id, user_id, child_id, order_snapshot, reason, status, short_code, created_at, expires_at, decided_at
FROM approvals
WHERE child_id = $1 AND status = 'pending' AND expires_at > now()
ORDER BY created_at DESC;

-- name: ListOpenApprovalsForUser :many
SELECT id, user_id, child_id, order_snapshot, reason, status, short_code, created_at, expires_at, decided_at
FROM approvals
WHERE user_id = $1 AND status IN ('pending', 'approved')
ORDER BY created_at DESC;

-- name: GetLatestApprovalByUser :one
SELECT id, user_id, child_id, order_snapshot, reason, status, short_code, created_at, expires_at, decided_at
FROM approvals
WHERE user_id = $1
ORDER BY created_at DESC
LIMIT 1;

-- name: CountProcessedMessages :one
SELECT count(*)::bigint FROM processed_messages;
-- name: GetConversationForUpdate :one
SELECT user_id, state, context, updated_at
FROM conversations
WHERE user_id = $1
FOR UPDATE;

-- name: CreateConversation :one
INSERT INTO conversations (user_id, state, context)
VALUES ($1, 'idle', '{}')
ON CONFLICT (user_id) DO NOTHING
RETURNING user_id, state, context, updated_at;

-- name: InsertOutboxTask :execrows
INSERT INTO message_outbox (dedup_key, task_type, payload)
VALUES ($1, $2, $3)
ON CONFLICT (dedup_key) DO NOTHING;

-- name: ClaimOutboxBatch :many
WITH due AS (
    SELECT message_outbox.id
    FROM message_outbox
    WHERE message_outbox.status IN ('pending', 'sending')
      AND message_outbox.available_at <= $1
    ORDER BY message_outbox.id
    LIMIT $2
    FOR UPDATE SKIP LOCKED
)
UPDATE message_outbox AS m
SET status = 'sending',
    attempts = m.attempts + 1,
    available_at = $3
FROM due
WHERE m.id = due.id
RETURNING m.id, m.dedup_key, m.task_type, m.payload, m.attempts;

-- name: MarkOutboxSent :execrows
UPDATE message_outbox
SET status = 'sent', sent_at = $2, last_error = NULL
WHERE id = $1 AND status = 'sending';

-- name: MarkOutboxRetry :execrows
UPDATE message_outbox
SET status = 'pending', available_at = $2, last_error = $3
WHERE id = $1 AND status = 'sending';

-- name: MarkOutboxDead :execrows
UPDATE message_outbox
SET status = 'dead', last_error = $2
WHERE id = $1 AND status = 'sending';

-- name: InsertConversationTurn :execrows
INSERT INTO conversation_turns (message_id, user_id)
VALUES ($1, $2)
ON CONFLICT (message_id) DO NOTHING;

-- name: GetConversationTurn :one
SELECT message_id, user_id, reply_text, delivered_at, created_at
FROM conversation_turns
WHERE message_id = $1;

-- name: SetConversationTurnReply :execrows
UPDATE conversation_turns
SET reply_text = $2
WHERE message_id = $1;

-- name: MarkConversationTurnDelivered :execrows
UPDATE conversation_turns
SET delivered_at = $2
WHERE message_id = $1 AND delivered_at IS NULL;

-- name: ClaimWorkerJob :one
INSERT INTO worker_jobs (job_key, state, started_at, attempts)
VALUES ($1, 'running', $2, 1)
ON CONFLICT (job_key) DO UPDATE
SET state = 'running',
    started_at = $2,
    attempts = worker_jobs.attempts + 1,
    updated_at = $2
WHERE worker_jobs.state = 'retry'
   OR (worker_jobs.state = 'running' AND worker_jobs.started_at < $3)
RETURNING job_key, state, attempts;

-- name: GetWorkerJob :one
SELECT job_key, state, attempts, started_at, finished_at, last_error, updated_at
FROM worker_jobs
WHERE job_key = $1;

-- name: CompleteWorkerJob :execrows
UPDATE worker_jobs
SET state = 'done', finished_at = $2, updated_at = $2, last_error = NULL
WHERE job_key = $1 AND state = 'running';

-- name: RetryWorkerJob :execrows
UPDATE worker_jobs
SET state = 'retry', last_error = $2, updated_at = $3
WHERE job_key = $1 AND state = 'running';

-- name: FailWorkerJob :execrows
UPDATE worker_jobs
SET state = 'failed', finished_at = $2, updated_at = $2, last_error = $3
WHERE job_key = $1 AND state IN ('running', 'retry');
