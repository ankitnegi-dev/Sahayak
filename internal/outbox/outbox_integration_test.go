//go:build integration

package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/outbox"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type recordingPublisher struct {
	mu    sync.Mutex
	tasks []jobs.Task
	err   error
}

func (p *recordingPublisher) Publish(_ context.Context, task jobs.Task) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.tasks = append(p.tasks, task)
	return nil
}

func (p *recordingPublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.tasks)
}

func (p *recordingPublisher) setError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testTask(messageID string) jobs.Task {
	return jobs.Task{
		Type:       jobs.TaskHandleInboundMessage,
		MessageID:  messageID,
		From:       "919812345678",
		Kind:       "text",
		Text:       "mere liye cab book karo",
		ReceivedAt: time.Now().UTC(),
	}
}

func countRows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestInbox_AcceptWritesBothRows(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)

	inbox := outbox.NewInbox(store.NewStore(pool))
	accepted, err := inbox.Accept(context.Background(), testTask("wamid.ATOMIC1"))
	require.NoError(t, err)
	require.True(t, accepted)

	require.Equal(t, 1, countRows(t, pool,
		"SELECT count(*) FROM processed_messages WHERE wa_message_id = $1", "wamid.ATOMIC1"))
	require.Equal(t, 1, countRows(t, pool,
		"SELECT count(*) FROM message_outbox WHERE dedup_key = $1", "msg:wamid.ATOMIC1"))
}

func TestInbox_DuplicateDeliveryCreatesOneOutboxRow(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)

	inbox := outbox.NewInbox(store.NewStore(pool))
	ctx := context.Background()

	first, err := inbox.Accept(ctx, testTask("wamid.DUP1"))
	require.NoError(t, err)
	require.True(t, first)

	second, err := inbox.Accept(ctx, testTask("wamid.DUP1"))
	require.NoError(t, err)
	require.False(t, second, "a second delivery must be reported as a duplicate")

	require.Equal(t, 1, countRows(t, pool,
		"SELECT count(*) FROM processed_messages WHERE wa_message_id = $1", "wamid.DUP1"))
	require.Equal(t, 1, countRows(t, pool,
		"SELECT count(*) FROM message_outbox WHERE dedup_key = $1", "msg:wamid.DUP1"))
}

// If the outbox insert fails, the processed_messages row must roll back with
// it. Otherwise the message is recorded as handled but no work exists, and
// Meta's retry is swallowed as a duplicate: permanent message loss.
func TestInbox_OutboxInsertFailureRollsBackInboxRow(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	_, err := pool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION test_reject_outbox_insert() RETURNS trigger AS $$
		BEGIN
			RAISE EXCEPTION 'outbox unavailable';
		END;
		$$ LANGUAGE plpgsql`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `
		CREATE TRIGGER test_reject_outbox_insert
		BEFORE INSERT ON message_outbox
		FOR EACH ROW EXECUTE FUNCTION test_reject_outbox_insert()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS test_reject_outbox_insert ON message_outbox")
		_, _ = pool.Exec(context.Background(), "DROP FUNCTION IF EXISTS test_reject_outbox_insert()")
	})

	inbox := outbox.NewInbox(store.NewStore(pool))
	accepted, err := inbox.Accept(ctx, testTask("wamid.ROLLBACK1"))
	require.Error(t, err)
	require.False(t, accepted)

	require.Equal(t, 0, countRows(t, pool,
		"SELECT count(*) FROM processed_messages WHERE wa_message_id = $1", "wamid.ROLLBACK1"),
		"the inbox row must be rolled back when the outbox insert fails")
	require.Equal(t, 0, countRows(t, pool,
		"SELECT count(*) FROM message_outbox WHERE dedup_key = $1", "msg:wamid.ROLLBACK1"))
}

// This is the exact ADR-025 recovery requirement. The relay cannot reach
// Redis, so its publish fails. The message ID stays recorded. Meta's retry is
// acknowledged as a duplicate. The outbox row is still there, and when the
// publisher recovers the same message is delivered and processed.
func TestInbox_FailedPublishDoesNotLoseMessage(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	st := store.NewStore(pool)
	inbox := outbox.NewInbox(st)

	// Start from the real clock: message_outbox.available_at defaults to the
	// database's now(), so a fictional past clock would make the first row not
	// yet due. The variable is advanced manually after this point.
	now := time.Now().UTC()
	pub := &recordingPublisher{err: errors.New("redis unavailable")}
	relay := &outbox.Relay{
		Store:       st,
		Publisher:   pub,
		Log:         discardLogger(),
		BatchSize:   10,
		Lease:       time.Minute,
		MaxAttempts: 5,
		BaseBackoff: time.Second,
		MaxBackoff:  time.Minute,
		Now:         func() time.Time { return now },
	}

	accepted, err := inbox.Accept(ctx, testTask("wamid.ADR025"))
	require.NoError(t, err)
	require.True(t, accepted)

	// The row is now due; one second of headroom covers the database clock.
	now = time.Now().UTC().Add(time.Second)
	result, err := relay.DrainOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Claimed)
	require.Equal(t, 1, result.Retried)

	// The message ID is durable and the outbox row is still pending.
	require.Equal(t, 1, countRows(t, pool,
		"SELECT count(*) FROM processed_messages WHERE wa_message_id = $1", "wamid.ADR025"))
	require.Equal(t, "pending", outboxStatus(t, pool, "msg:wamid.ADR025"))

	// Meta retries. The webhook sees the ID as a duplicate, which is correct:
	// the outbox row means the message is not lost.
	retryAccepted, err := inbox.Accept(ctx, testTask("wamid.ADR025"))
	require.NoError(t, err)
	require.False(t, retryAccepted)
	require.Equal(t, 1, countRows(t, pool,
		"SELECT count(*) FROM message_outbox WHERE dedup_key = $1", "msg:wamid.ADR025"))

	// Redis recovers. The relay publishes the row that was written before the
	// failure and marks it sent.
	pub.setError(nil)
	now = now.Add(2 * time.Second)
	result, err = relay.DrainOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Sent)
	require.Equal(t, 1, pub.count())
	require.Equal(t, "sent", outboxStatus(t, pool, "msg:wamid.ADR025"))
}

func TestRelay_RetryLastErrorRedactsMessageText(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	st := store.NewStore(pool)
	inbox := outbox.NewInbox(st)
	task := testTask("wamid.REDACT_RETRY")
	pub := &recordingPublisher{err: fmt.Errorf("publish %q to +%s failed", task.Text, task.From)}
	now := time.Now().UTC()
	relay := &outbox.Relay{
		Store:       st,
		Publisher:   pub,
		Log:         discardLogger(),
		BatchSize:   10,
		Lease:       time.Minute,
		MaxAttempts: 5,
		BaseBackoff: time.Second,
		MaxBackoff:  time.Minute,
		Now:         func() time.Time { return now },
	}

	accepted, err := inbox.Accept(ctx, task)
	require.NoError(t, err)
	require.True(t, accepted)

	now = time.Now().UTC().Add(time.Second)
	result, err := relay.DrainOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Retried)

	var lastError string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT last_error FROM message_outbox WHERE dedup_key = $1",
		"msg:wamid.REDACT_RETRY").Scan(&lastError))
	require.NotContains(t, lastError, task.Text, "message_outbox.last_error must not contain message text")
	require.NotContains(t, lastError, task.From, "message_outbox.last_error must not contain a phone number")
	require.Contains(t, lastError, "[redacted]")
}

func TestRelay_DeadLastErrorRedactsMessageText(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	st := store.NewStore(pool)
	inbox := outbox.NewInbox(st)
	task := testTask("wamid.REDACT_DEAD")
	pub := &recordingPublisher{err: fmt.Errorf("publish %q to +%s failed", task.Text, task.From)}
	now := time.Now().UTC()
	relay := &outbox.Relay{
		Store:       st,
		Publisher:   pub,
		Log:         discardLogger(),
		BatchSize:   10,
		Lease:       time.Minute,
		MaxAttempts: 1,
		BaseBackoff: time.Second,
		MaxBackoff:  time.Minute,
		Now:         func() time.Time { return now },
	}

	accepted, err := inbox.Accept(ctx, task)
	require.NoError(t, err)
	require.True(t, accepted)

	now = time.Now().UTC().Add(time.Second)
	result, err := relay.DrainOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Dead)

	var lastError string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT last_error FROM message_outbox WHERE dedup_key = $1",
		"msg:wamid.REDACT_DEAD").Scan(&lastError))
	require.NotContains(t, lastError, task.Text, "message_outbox.last_error must not contain message text")
	require.NotContains(t, lastError, task.From, "message_outbox.last_error must not contain a phone number")
	require.Contains(t, lastError, "[redacted]")
}

func TestRelay_PublishFailureRetriesWithBackoffThenSucceeds(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	st := store.NewStore(pool)
	inbox := outbox.NewInbox(st)

	// Start from the real clock: message_outbox.available_at defaults to the
	// database's now(), so a fictional past clock would make the first row not
	// yet due. The variable is advanced manually after this point.
	now := time.Now().UTC()
	pub := &recordingPublisher{err: errors.New("redis unavailable")}
	relay := &outbox.Relay{
		Store:       st,
		Publisher:   pub,
		Log:         discardLogger(),
		BatchSize:   10,
		Lease:       time.Minute,
		MaxAttempts: 5,
		BaseBackoff: time.Second,
		MaxBackoff:  time.Minute,
		Now:         func() time.Time { return now },
	}

	accepted, err := inbox.Accept(ctx, testTask("wamid.BACKOFF"))
	require.NoError(t, err)
	require.True(t, accepted)

	now = time.Now().UTC().Add(time.Second)
	result, err := relay.DrainOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Retried)
	require.Equal(t, "pending", outboxStatus(t, pool, "msg:wamid.BACKOFF"))

	// Not yet due: the exponential backoff has not elapsed.
	result, err = relay.DrainOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, result.Claimed)

	// After the delay the row is claimable again.
	now = now.Add(2 * time.Second)
	pub.setError(nil)
	result, err = relay.DrainOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Sent)
	require.Equal(t, "sent", outboxStatus(t, pool, "msg:wamid.BACKOFF"))
	require.Equal(t, 0, countRows(t, pool,
		"SELECT count(*) FROM message_outbox WHERE dedup_key = $1 AND last_error IS NOT NULL",
		"msg:wamid.BACKOFF"), "success must clear last_error")
}

func TestRelay_ExhaustedPublishAttemptsDeadLettersWithAudit(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	st := store.NewStore(pool)
	inbox := outbox.NewInbox(st)

	// Start from the real clock: message_outbox.available_at defaults to the
	// database's now(), so a fictional past clock would make the first row not
	// yet due. The variable is advanced manually after this point.
	now := time.Now().UTC()
	pub := &recordingPublisher{err: errors.New("redis unavailable")}
	relay := &outbox.Relay{
		Store:       st,
		Publisher:   pub,
		Log:         discardLogger(),
		BatchSize:   10,
		Lease:       time.Minute,
		MaxAttempts: 2,
		BaseBackoff: time.Second,
		MaxBackoff:  time.Second,
		Now:         func() time.Time { return now },
	}

	accepted, err := inbox.Accept(ctx, testTask("wamid.DEAD"))
	require.NoError(t, err)
	require.True(t, accepted)

	now = time.Now().UTC().Add(time.Second)
	for i := 0; i < 2; i++ {
		_, err := relay.DrainOnce(ctx)
		require.NoError(t, err)
		now = now.Add(2 * time.Second)
	}

	require.Equal(t, "dead", outboxStatus(t, pool, "msg:wamid.DEAD"))
	require.Equal(t, 1, countRows(t, pool,
		"SELECT count(*) FROM audit_log WHERE action = 'outbox_dead' AND entity_id = $1", "msg:wamid.DEAD"))
}

func outboxStatus(t *testing.T, pool *pgxpool.Pool, dedupKey string) string {
	t.Helper()
	var status string
	err := pool.QueryRow(context.Background(),
		"SELECT status FROM message_outbox WHERE dedup_key = $1", dedupKey).Scan(&status)
	require.NoError(t, err)
	return status
}
