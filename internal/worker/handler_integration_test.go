//go:build integration

package worker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/app"
	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/identity"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/ankitnegi-dev/Sahayak/internal/voice"
	"github.com/ankitnegi-dev/Sahayak/internal/worker"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	unknownSenderReplyText = "Namaste. Yeh Sahayak ka number hai. Aapka number kisi family account se juda nahi hai. Kripya apne family member se sampark karein."
	childInvalidReplyText  = "Reply APPROVE <code> or DENY <code>. Example: APPROVE A1B2C3"
)

type fakeResolver map[string]string

func (r fakeResolver) ResolveUser(_ context.Context, phone string) (string, string, error) {
	id, ok := r[phone]
	if !ok {
		return "", "", errors.New("unknown sender")
	}
	return id, "parent", nil
}

type fakeRoleResolver struct {
	userID string
	role   string
	err    error
}

func (r fakeRoleResolver) ResolveUser(context.Context, string) (string, string, error) {
	if r.err != nil {
		return "", "", r.err
	}
	return r.userID, r.role, nil
}

type noApprovalDecisions struct{}

func (noApprovalDecisions) DecideApprovalMessage(context.Context, string, string, string, bool) (conversation.Approval, error) {
	return conversation.Approval{}, errors.New("approval decision must not be attempted")
}

type fakeSender struct {
	mu       sync.Mutex
	messages []struct{ To, Text string }
	err      error
}

func (s *fakeSender) SendText(_ context.Context, to, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.messages = append(s.messages, struct{ To, Text string }{To: to, Text: text})
	return nil
}

func (s *fakeSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

func (s *fakeSender) setError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *fakeSender) lastText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.messages) == 0 {
		return ""
	}
	return s.messages[len(s.messages)-1].Text
}

func (s *fakeSender) lastTo() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.messages) == 0 {
		return ""
	}
	return s.messages[len(s.messages)-1].To
}

type fakeProcessor struct {
	mu    sync.Mutex
	calls int
	fn    func(context.Context, string, string) (conversation.Reply, error)
}

func (p *fakeProcessor) Handle(ctx context.Context, userID, text string) (conversation.Reply, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return p.fn(ctx, userID, text)
}

func (p *fakeProcessor) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type fakeVoice struct {
	text  string
	err   error
	calls int
}

func (v *fakeVoice) Transcribe(context.Context, string, string) (string, error) {
	v.calls++
	if v.err != nil {
		return "", v.err
	}
	return v.text, nil
}

type fakeVoiceFailures struct {
	parents []string
}

func (f *fakeVoiceFailures) NotifyVoiceUnusable(_ context.Context, parentID string) error {
	f.parents = append(f.parents, parentID)
	return nil
}

func audioTask(messageID string) jobs.Task {
	return jobs.Task{
		Type:       jobs.TaskHandleInboundMessage,
		MessageID:  messageID,
		From:       "+919812345678",
		Kind:       "audio",
		MediaID:    "MEDIA-" + messageID,
		MimeType:   "audio/ogg; codecs=opus",
		ReceivedAt: time.Now().UTC(),
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func textTask(messageID, text string) jobs.Task {
	return jobs.Task{
		Type:       jobs.TaskHandleInboundMessage,
		MessageID:  messageID,
		From:       "+919812345678",
		Kind:       "text",
		Text:       text,
		ReceivedAt: time.Now().UTC(),
	}
}

func newHandler(t *testing.T, pool *pgxpool.Pool, processor worker.Processor, sender worker.Sender) *worker.Handler {
	t.Helper()
	return worker.NewHandler(worker.Options{
		Store:     store.NewStore(pool),
		Processor: processor,
		Resolver:  fakeResolver{"+919812345678": userIDFromDB(t, pool)},
		Sender:    sender,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
}

func userIDFromDB(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(),
		`INSERT INTO users (phone, role, language) VALUES ('+919812345678', 'parent', 'hi')
		 ON CONFLICT (phone) DO UPDATE SET phone = EXCLUDED.phone
		 RETURNING id::text`).
		Scan(&id)
	require.NoError(t, err)
	return id
}

func workerJobState(t *testing.T, pool *pgxpool.Pool, key string) string {
	t.Helper()
	var state string
	err := pool.QueryRow(context.Background(),
		"SELECT state FROM worker_jobs WHERE job_key = $1", key).Scan(&state)
	require.NoError(t, err)
	return state
}

func count(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestWorker_TransientFailureRetriesThenSuccess(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)

	var calls int32
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return conversation.Reply{}, errors.New("database briefly unavailable")
		}
		return conversation.Reply{Text: "booked"}, nil
	}}
	sender := &fakeSender{}
	h := newHandler(t, pool, processor, sender)
	task := textTask("wamid.TRANSIENT1", "haan")

	err := h.Process(context.Background(), task)
	require.Error(t, err, "a transient failure must be returned so asynq retries")
	require.Equal(t, 0, sender.count())
	require.Equal(t, "retry", workerJobState(t, pool, jobs.MessageJobKey(task.MessageID)))
	require.Equal(t, 1, count(t, pool,
		"SELECT count(*) FROM worker_jobs WHERE job_key = $1 AND last_error IS NOT NULL",
		jobs.MessageJobKey(task.MessageID)), "a retry must record a diagnostic")

	err = h.Process(context.Background(), task)
	require.NoError(t, err)
	require.Equal(t, 1, sender.count())
	require.Equal(t, "done", workerJobState(t, pool, jobs.MessageJobKey(task.MessageID)))
	require.Equal(t, 0, count(t, pool,
		"SELECT count(*) FROM worker_jobs WHERE job_key = $1 AND last_error IS NOT NULL",
		jobs.MessageJobKey(task.MessageID)), "success must clear last_error")
	require.Equal(t, int32(2), atomic.LoadInt32(&calls))
}

func TestWorker_PermanentFailureDeadLettersOnce(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)

	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{}, jobs.Permanent(errors.New("unknown sender"))
	}}
	sender := &fakeSender{}
	h := newHandler(t, pool, processor, sender)
	task := textTask("wamid.PERMANENT1", "haan")

	require.NoError(t, h.Process(context.Background(), task))
	require.Equal(t, "failed", workerJobState(t, pool, jobs.MessageJobKey(task.MessageID)))
	require.Equal(t, 1, count(t, pool,
		"SELECT count(*) FROM audit_log WHERE action = 'job_dead_letter' AND entity_id = $1",
		jobs.MessageJobKey(task.MessageID)))
	require.Equal(t, 1, count(t, pool,
		"SELECT count(*) FROM message_outbox WHERE dedup_key = $1", jobs.ApologyJobKey(task.MessageID)))

	// A retry of the same job must not send a second apology or add a second
	// audit row. The apology itself lives in the outbox and is delivered once.
	require.NoError(t, h.Process(context.Background(), task))
	require.Equal(t, 1, count(t, pool,
		"SELECT count(*) FROM audit_log WHERE action = 'job_dead_letter' AND entity_id = $1",
		jobs.MessageJobKey(task.MessageID)))
	require.Equal(t, 1, count(t, pool,
		"SELECT count(*) FROM message_outbox WHERE dedup_key = $1", jobs.ApologyJobKey(task.MessageID)))
}

func TestWorker_SameJobTwiceProcessesOnce(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)

	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "hello"}, nil
	}}
	sender := &fakeSender{}
	h := newHandler(t, pool, processor, sender)
	task := textTask("wamid.DUPE1", "hello")

	require.NoError(t, h.Process(context.Background(), task))
	require.NoError(t, h.Process(context.Background(), task))

	require.Equal(t, 1, processor.callCount(), "the second delivery must be skipped by the job guard")
	require.Equal(t, 1, sender.count())
}

func TestWorker_ConcurrentSameJobSendsOneReply(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		once.Do(func() { close(started) })
		<-release
		return conversation.Reply{Text: "hello"}, nil
	}}
	sender := &fakeSender{}
	h1 := newHandler(t, pool, processor, sender)
	h2 := newHandler(t, pool, processor, sender)
	task := textTask("wamid.CONCURRENT1", "hello")

	errs := make(chan error, 2)
	go func() { errs <- h1.Process(context.Background(), task) }()
	<-started
	go func() { errs <- h2.Process(context.Background(), task) }()

	// Give the second worker time to see the running guard and skip.
	time.Sleep(80 * time.Millisecond)
	close(release)

	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	require.Equal(t, 1, processor.callCount(), "only one worker may run the job")
	require.Equal(t, 1, sender.count(), "only one reply may be sent")
}

func TestWorker_ConcurrentSameJobCreatesAtMostOneOrder(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	_, err := pool.Exec(ctx,
		"INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', '123 Main St'), ($1, 'mandir', 'Temple Rd')",
		userID)
	require.NoError(t, err)

	st := store.NewStore(pool)
	engine := conversation.NewEngine(st, llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, &conversation.FakeNotifier{}, nil)

	_, err = engine.Handle(ctx, userID, "ghar se mandir jaana hai")
	require.NoError(t, err)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	processor := &blockingProcessor{
		inner:   engine,
		started: started,
		release: release,
		once:    &once,
	}

	sender := &fakeSender{}
	h1 := worker.NewHandler(worker.Options{
		Store:     st,
		Processor: processor,
		Resolver:  fakeResolver{"+919812345678": userID},
		Sender:    sender,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
	h2 := worker.NewHandler(worker.Options{
		Store:     st,
		Processor: processor,
		Resolver:  fakeResolver{"+919812345678": userID},
		Sender:    sender,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
	task := textTask("wamid.CONCURRENTORDER1", "haan")

	errs := make(chan error, 2)
	go func() { errs <- h1.Process(ctx, task) }()
	<-started
	go func() { errs <- h2.Process(ctx, task) }()

	// Let the second worker see the live claim and skip.
	time.Sleep(80 * time.Millisecond)
	close(release)

	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM orders WHERE user_id = $1", userID),
		"two concurrent deliveries must create at most one order")
	require.Equal(t, 1, sender.count(), "two concurrent deliveries must send exactly one reply")
}

// blockingProcessor pauses the first caller inside the processor so a second
// worker has time to attempt the same job while the first claim is live.
type blockingProcessor struct {
	inner   worker.Processor
	started chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (p *blockingProcessor) Handle(ctx context.Context, userID, text string) (conversation.Reply, error) {
	p.once.Do(func() { close(p.started) })
	<-p.release
	return p.inner.Handle(ctx, userID, text)
}

func TestWorker_SameJobTwiceCreatesAtMostOneOrder(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	_, err := pool.Exec(ctx,
		"INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', '123 Main St'), ($1, 'mandir', 'Temple Rd')",
		userID)
	require.NoError(t, err)

	st := store.NewStore(pool)
	engine := conversation.NewEngine(st, llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, &conversation.FakeNotifier{}, nil)

	// Reach the confirmation state, then process the same confirmation job
	// twice. The worker guard must skip the second one.
	_, err = engine.Handle(ctx, userID, "ghar se mandir jaana hai")
	require.NoError(t, err)

	sender := &fakeSender{}
	h := worker.NewHandler(worker.Options{
		Store:     st,
		Processor: engine,
		Resolver:  fakeResolver{"+919812345678": userID},
		Sender:    sender,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
	task := textTask("wamid.ORDER1", "haan")

	require.NoError(t, h.Process(ctx, task))
	require.NoError(t, h.Process(ctx, task))

	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM orders WHERE user_id = $1", userID))
	require.Equal(t, 1, sender.count())
}

func TestWorker_RetryLastErrorRedactsMessageText(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const text = "mere liye cab book karo"
	const phone = "+919812345678"
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{}, fmt.Errorf("temporary failure for %q at %s", text, phone)
	}}
	h := newHandler(t, pool, processor, &fakeSender{})
	task := textTask("wamid.REDACT_RETRY", text)

	require.Error(t, h.Process(ctx, task))

	var lastError string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT last_error FROM worker_jobs WHERE job_key = $1",
		jobs.MessageJobKey(task.MessageID)).Scan(&lastError))
	require.NotContains(t, lastError, text, "worker_jobs.last_error must not contain message text")
	require.NotContains(t, lastError, "919812345678", "worker_jobs.last_error must not contain a phone number")
	require.Contains(t, lastError, "[redacted]")
}

func TestWorker_DeadLetterLastErrorRedactsMessageText(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const text = "mere liye cab book karo"
	const phone = "+919812345678"
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{}, jobs.Permanent(fmt.Errorf("permanent failure for %q at %s", text, phone))
	}}
	h := newHandler(t, pool, processor, &fakeSender{})
	task := textTask("wamid.REDACT_DEAD", text)

	require.NoError(t, h.Process(ctx, task))

	var lastError string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT last_error FROM worker_jobs WHERE job_key = $1",
		jobs.MessageJobKey(task.MessageID)).Scan(&lastError))
	require.NotContains(t, lastError, text, "worker_jobs.last_error must not contain message text")
	require.NotContains(t, lastError, "919812345678", "worker_jobs.last_error must not contain a phone number")
	require.Contains(t, lastError, "[redacted]")
}

func TestWorker_ApologyIsSentOnceAcrossDuplicateDeliveries(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{}, jobs.Permanent(errors.New("bad job"))
	}}
	sender := &fakeSender{}
	h := newHandler(t, pool, processor, sender)
	task := textTask("wamid.APOLOGY1", "haan")

	require.NoError(t, h.Process(ctx, task))

	var raw []byte
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT payload FROM message_outbox WHERE dedup_key = $1",
		jobs.ApologyJobKey(task.MessageID)).Scan(&raw))
	var apology jobs.Task
	require.NoError(t, json.Unmarshal(raw, &apology))
	require.Equal(t, jobs.TaskSendApology, apology.Type)
	require.Equal(t, task.From, apology.From)
	require.NotEmpty(t, apology.Text)

	require.NoError(t, h.ProcessApology(ctx, apology))
	require.NoError(t, h.ProcessApology(ctx, apology))
	require.Equal(t, 1, sender.count(), "a duplicate apology delivery must not send twice")
}

func TestWorker_DefaultJobTimeoutIsShorterThanLease(t *testing.T) {
	require.Less(t, worker.DefaultJobTimeout, worker.DefaultJobLease,
		"the job deadline must fire before another worker may take the lease")
}

// TestWorker_JobDeadlineCancelsBeforeLeaseTakeover proves the handler applies a
// context deadline shorter than the claim lease. Without the deadline, a slow
// processor keeps the live claim until the lease expires, and a second worker
// can take the same job while the first is still running.
func TestWorker_JobDeadlineCancelsBeforeLeaseTakeover(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	const lease = 2 * time.Second
	const jobTimeout = 100 * time.Millisecond

	started := make(chan struct{})
	deadline := make(chan error, 1)
	processor := &fakeProcessor{fn: func(pctx context.Context, _ string, _ string) (conversation.Reply, error) {
		close(started)
		select {
		case <-pctx.Done():
			deadline <- pctx.Err()
			return conversation.Reply{}, pctx.Err()
		case <-time.After(5 * time.Second):
			err := errors.New("processor ran without a deadline")
			deadline <- err
			return conversation.Reply{}, err
		}
	}}
	sender := &fakeSender{}
	h1 := worker.NewHandler(worker.Options{
		Store:      store.NewStore(pool),
		Processor:  processor,
		Resolver:   fakeResolver{"+919812345678": userID},
		Sender:     sender,
		Log:        discardLogger(),
		JobLease:   lease,
		JobTimeout: jobTimeout,
	})
	secondProcessor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "second"}, nil
	}}
	h2 := worker.NewHandler(worker.Options{
		Store:      store.NewStore(pool),
		Processor:  secondProcessor,
		Resolver:   fakeResolver{"+919812345678": userID},
		Sender:     sender,
		Log:        discardLogger(),
		JobLease:   lease,
		JobTimeout: jobTimeout,
	})
	task := textTask("wamid.DEADLINE1", "hello")

	firstErr := make(chan error, 1)
	start := time.Now()
	go func() { firstErr <- h1.Process(ctx, task) }()
	<-started

	// While the first handler is still running, a second worker must see the
	// live claim and skip. The first handler then cancels at jobTimeout,
	// well before the lease can be taken over.
	require.NoError(t, h2.Process(ctx, task))
	require.Error(t, <-firstErr)
	elapsed := time.Since(start)
	require.Less(t, elapsed, lease, "the handler must be cancelled before the lease expires")
	require.Equal(t, context.DeadlineExceeded, <-deadline)
	require.Equal(t, 0, secondProcessor.callCount(), "a live claim must not be taken over")
	require.Equal(t, "retry", workerJobState(t, pool, jobs.MessageJobKey(task.MessageID)))
	require.Equal(t, 0, sender.count())

	// The timed-out job is retryable and the retry can now run normally.
	require.NoError(t, h2.Process(ctx, task))
	require.Equal(t, 1, secondProcessor.callCount())
	require.Equal(t, 1, sender.count())
}

// TestWorker_RedeliveryAfterEngineCommitDoesNotRerunConversation simulates a
// worker that dies after the engine transaction committed but before the reply
// was sent. The redelivery must send the stored reply, not run the conversation
// again and produce a contradictory answer or a second order.
func TestWorker_RedeliveryAfterEngineCommitDoesNotRerunConversation(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	_, err := pool.Exec(ctx,
		"INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', '123 Main St'), ($1, 'mandir', 'Temple Rd')",
		userID)
	require.NoError(t, err)

	st := store.NewStore(pool)
	booker := &conversation.FakeBooker{}
	engine := conversation.NewEngine(st, llm.FakeExtractor{}, booker,
		&conversation.PermissiveSafety{}, &conversation.FakeNotifier{}, nil)

	_, err = engine.Handle(ctx, userID, "ghar se mandir jaana hai")
	require.NoError(t, err)

	const messageID = "wamid.CRASH_MARKER1"
	var committedReply string
	crashing := &fakeProcessor{fn: func(pctx context.Context, uid, text string) (conversation.Reply, error) {
		reply, err := engine.HandleMessage(pctx, messageID, uid, text)
		require.NoError(t, err)
		committedReply = reply.Text
		panic("simulated worker death after the engine committed")
	}}
	sender := &fakeSender{}
	h1 := worker.NewHandler(worker.Options{
		Store:     st,
		Processor: crashing,
		Resolver:  fakeResolver{"+919812345678": userID},
		Sender:    sender,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
	task := textTask(messageID, "haan")

	func() {
		defer func() {
			require.NotNil(t, recover(), "the simulated crash must panic")
		}()
		_ = h1.Process(ctx, task)
	}()

	require.Contains(t, committedReply, "book ho gaya")
	require.Equal(t, 0, sender.count(), "the crashed worker must not have sent a reply")

	// Until delivery, the marker must keep the reply so the redelivery can
	// send exactly what the committed engine turn produced.
	var undeliveredReply string
	var undeliveredAt pgtype.Timestamptz
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT reply_text, delivered_at FROM conversation_turns WHERE message_id = $1",
		messageID).Scan(&undeliveredReply, &undeliveredAt))
	require.Equal(t, committedReply, undeliveredReply,
		"an undelivered turn must retain the reply for crash replay")
	require.False(t, undeliveredAt.Valid, "the crashed worker must not have marked the turn delivered")

	// The redelivery arrives after the crashed claim's lease. It must take over
	// the same guard row and replay the stored reply.
	_, err = pool.Exec(ctx,
		"UPDATE worker_jobs SET started_at = now() - interval '5 minutes' WHERE job_key = $1",
		jobs.MessageJobKey(messageID))
	require.NoError(t, err)

	replayProcessor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "CONTRADICTORY RERUN"}, nil
	}}
	h2 := worker.NewHandler(worker.Options{
		Store:     st,
		Processor: replayProcessor,
		Resolver:  fakeResolver{"+919812345678": userID},
		Sender:    sender,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
	require.NoError(t, h2.Process(ctx, task))

	require.Equal(t, 0, replayProcessor.callCount(),
		"a committed turn must be replayed from the marker, not processed again")
	require.Equal(t, 1, sender.count(), "the parent receives exactly one reply")
	require.Equal(t, committedReply, sender.lastText(),
		"the parent receives the stored reply, not a contradictory second answer")
	require.Equal(t, 1, booker.BookCalls, "the replay must not book again")
	require.Equal(t, 1, count(t, pool,
		"SELECT count(*) FROM orders WHERE user_id = $1", userID),
		"the replay must not create a second order")

	var storedReply string
	var deliveredAt pgtype.Timestamptz
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT reply_text, delivered_at FROM conversation_turns WHERE message_id = $1",
		messageID).Scan(&storedReply, &deliveredAt))
	require.True(t, deliveredAt.Valid, "the replayed reply must be marked delivered")
	require.Empty(t, storedReply,
		"a delivered turn must not retain outbound reply text")
}

// An unknown number never reaches the engine and receives one polite reply per
// window. The second message is recorded and completed silently.
func TestWorker_UnknownSenderGetsOnePoliteReplyAndSkipsEngine(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	sender := &fakeSender{}
	newHandler := func(clock time.Time) *worker.Handler {
		return worker.NewHandler(worker.Options{
			Store:     store.NewStore(pool),
			Processor: processor,
			Resolver:  fakeRoleResolver{err: identity.ErrUnknownSender},
			Sender:    sender,
			Log:       discardLogger(),
			JobLease:  time.Minute,
			Now:       func() time.Time { return clock },
		})
	}

	h := newHandler(now)
	require.NoError(t, h.Process(ctx, textTask("wamid.UNKNOWN1", "hello")))
	require.Equal(t, 1, sender.count())
	require.Equal(t, "+919812345678", sender.lastTo(),
		"a bare webhook number must be sent back as E.164 so Meta does not prepend the country code")
	require.Equal(t, unknownSenderReplyText, sender.lastText())
	require.NotContains(t, sender.lastText(), "9812345678", "the reply must not echo the phone number")
	require.Equal(t, 0, processor.callCount(), "an unknown sender must never reach the engine")
	require.Equal(t, "done", workerJobState(t, pool, jobs.MessageJobKey("wamid.UNKNOWN1")))

	// The limiter row stores the canonical phone and the time of the one
	// reply. It stores nothing else: no text, no account, no audio.
	var storedPhone string
	var lastReplied time.Time
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT phone, last_replied_at FROM unknown_senders").Scan(&storedPhone, &lastReplied))
	require.Equal(t, "+919812345678", storedPhone)
	require.True(t, lastReplied.Equal(now), "the row records when the one reply was claimed")
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM users WHERE phone = '+919812345678'"),
		"replying to an unknown number must not create an account")

	require.NoError(t, h.Process(ctx, textTask("wamid.UNKNOWN2", "hello again")))
	require.NoError(t, h.Process(ctx, textTask("wamid.UNKNOWN2B", "and again")))
	require.Equal(t, 1, sender.count(), "messages inside the window must be suppressed")
	require.Equal(t, 0, processor.callCount())
	require.Equal(t, "done", workerJobState(t, pool, jobs.MessageJobKey("wamid.UNKNOWN2")))
	require.Equal(t, "done", workerJobState(t, pool, jobs.MessageJobKey("wamid.UNKNOWN2B")))

	var unchanged time.Time
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT last_replied_at FROM unknown_senders WHERE phone = '+919812345678'").Scan(&unchanged))
	require.True(t, unchanged.Equal(lastReplied), "suppressed messages must not extend the window")

	later := newHandler(now.Add(25 * time.Hour))
	require.NoError(t, later.Process(ctx, textTask("wamid.UNKNOWN3", "hello after a day")))
	require.Equal(t, 2, sender.count(), "a message after the window may receive one reply again")
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM unknown_senders"))
}

// A seeded phone whose family link is pending or revoked is outside the
// family for routing purposes. It must get exactly the same reply as a phone
// with no account, so the reply cannot be used to enumerate accounts.
func TestWorker_UnknownSenderReplyIsIdenticalForSeededAndUnseededNumbers(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const pendingPhone = "+919800000161"
	const revokedPhone = "+919800000163"
	const unseededPhone = "+919811111161"
	parentID := testutil.CreateUser(t, pool, "+919800000162", "parent")
	pendingChildID := testutil.CreateUser(t, pool, pendingPhone, "child")
	revokedChildID := testutil.CreateUser(t, pool, revokedPhone, "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'pending'), ($3, $2, 'revoked')",
		pendingChildID, parentID, revokedChildID)
	require.NoError(t, err)
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users WHERE phone = $1", pendingPhone))
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users WHERE phone = $1", revokedPhone))
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM users WHERE phone = $1", unseededPhone))

	// Use the production resolver, not a fake: the fixture and the routing
	// must agree, otherwise this test proves only what the fake was told.
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool, app.NewPhoneResolver(store.NewStore(pool)),
		processor, nil, sender, nil)

	for _, tc := range []struct{ messageID, phone string }{
		{"wamid.PENDING_CHILD", pendingPhone},
		{"wamid.REVOKED_CHILD", revokedPhone},
		{"wamid.NEVER_SEEDED", unseededPhone},
	} {
		task := textTask(tc.messageID, "hello")
		task.From = tc.phone
		require.NoError(t, h.Process(ctx, task))
		require.Equal(t, unknownSenderReplyText, sender.lastText(), "phone %s", tc.phone)
	}

	require.Equal(t, 3, sender.count())
	require.Equal(t, 0, processor.callCount())
	require.Equal(t, 3, count(t, pool, "SELECT count(*) FROM unknown_senders"))
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users WHERE phone = $1", pendingPhone))
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users WHERE phone = $1", revokedPhone))
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM users WHERE phone = $1", unseededPhone))
}

// A child with an active link is a known family member. It must be routed to
// approval handling and never receive the unknown-sender reply, even when the
// message is not an approval command.
func TestWorker_ActiveChildNeverGetsUnknownSenderReply(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const childPhone = "+919800000171"
	parentID := testutil.CreateUser(t, pool, "+919800000172", "parent")
	childID := testutil.CreateUser(t, pool, childPhone, "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)

	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool, app.NewPhoneResolver(store.NewStore(pool)),
		processor, noApprovalDecisions{}, sender, nil)

	task := textTask("wamid.ACTIVE_CHILD", "hello")
	task.From = "919800000171" // Meta sends bare digits; the resolver canonicalises.
	require.NoError(t, h.Process(ctx, task))

	require.Equal(t, 1, sender.count())
	require.Equal(t, childInvalidReplyText, sender.lastText())
	require.NotEqual(t, unknownSenderReplyText, sender.lastText())
	require.Equal(t, 0, processor.callCount())
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM unknown_senders WHERE phone = $1", childPhone))
}

// A child message goes to the approval handler, not the conversation engine.
// The actor is the verified sender, so a child linked to the parent can decide
// the code and the parent receives the engine's notification.
func TestWorker_ChildMessageRoutesToApprovalHandler(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	parentID := testutil.CreateUser(t, pool, "+919800000001", "parent")
	childID := testutil.CreateUser(t, pool, "+919800000002", "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		"INSERT INTO conversations (user_id, state, context) VALUES ($1, 'awaiting_approval', $2)",
		parentID, `{"pickup":"Home","drop":"Temple","request_id":"req-1"}`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		"INSERT INTO approvals (user_id, child_id, order_snapshot, reason, short_code, expires_at) "+
			"VALUES ($1, $2, $3, 'safety', 'ABC123', now() + interval '15 minutes')",
		parentID, childID, `{"pickup":"Home","drop":"Temple","request_id":"req-1"}`)
	require.NoError(t, err)

	notifier := &conversation.FakeNotifier{}
	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, notifier, nil)

	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	sender := &fakeSender{}
	h := worker.NewHandler(worker.Options{
		Store:     store.NewStore(pool),
		Processor: processor,
		Resolver:  fakeRoleResolver{userID: childID, role: "child"},
		Sender:    sender,
		Approvals: engine,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
	task := textTask("wamid.CHILD1", "approve abc123")
	task.From = "919800000002"

	require.NoError(t, h.Process(ctx, task))
	require.Equal(t, 0, processor.callCount(), "a child message must not run the conversation engine")
	require.Equal(t, 1, sender.count())
	require.Equal(t, "Approved. The parent will confirm the ride.", sender.lastText())

	var status string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT status FROM approvals WHERE short_code = 'ABC123'").Scan(&status))
	require.Equal(t, "approved", status)
	require.NotEmpty(t, notifier.Messages, "the parent must be notified of the decision")
	require.Equal(t, parentID, notifier.Messages[len(notifier.Messages)-1].To)

	invalid := textTask("wamid.CHILD2", "kya main approve karun?")
	invalid.From = "919800000002"
	require.NoError(t, h.Process(ctx, invalid))
	require.Equal(t, 2, sender.count())
	require.Equal(t, childInvalidReplyText, sender.lastText())
	require.Equal(t, 0, processor.callCount())
}

// A voice note is transcribed and then follows the same engine path as typed
// text. The engine never sees audio and the reply is sent once.
func TestWorker_VoiceNoteTranscribesThenReachesEngine(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	_, err := pool.Exec(ctx,
		"INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', '123 Main St'), ($1, 'mandir', 'Temple Rd')",
		userID)
	require.NoError(t, err)

	transcriber := &fakeVoice{text: "ghar se mandir jaana hai"}
	sender := &fakeSender{}
	h := worker.NewHandler(worker.Options{
		Store: store.NewStore(pool),
		Processor: conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
			&conversation.PermissiveSafety{}, &conversation.FakeNotifier{}, nil),
		Resolver: fakeResolver{"+919812345678": userID},
		Sender:   sender,
		Voice:    transcriber,
		Log:      discardLogger(),
		JobLease: time.Minute,
	})

	require.NoError(t, h.Process(ctx, audioTask("wamid.VOICE1")))
	require.Equal(t, 1, transcriber.calls)
	require.Equal(t, 1, sender.count())
	require.Contains(t, sender.lastText(), "Kya yeh sahi hai", "the engine must run on the transcript")
	require.Equal(t, "done", workerJobState(t, pool, jobs.MessageJobKey("wamid.VOICE1")))
}

// Three unusable voice notes produce two repeat requests, then one family
// notification. The engine is never called with a guessed transcript.
func TestWorker_UnusableVoiceAsksTwiceThenNotifiesChild(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	parentID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	childID := testutil.CreateUser(t, pool, "+919800000002", "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)

	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	transcriber := &fakeVoice{err: fmt.Errorf("%w: low confidence", voice.ErrUnusable)}
	failures := &fakeVoiceFailures{}
	sender := &fakeSender{}
	h := worker.NewHandler(worker.Options{
		Store:         store.NewStore(pool),
		Processor:     processor,
		Resolver:      fakeResolver{"+919812345678": parentID},
		Sender:        sender,
		Voice:         transcriber,
		VoiceFailures: failures,
		Log:           discardLogger(),
		JobLease:      time.Minute,
	})

	require.NoError(t, h.Process(ctx, audioTask("wamid.VOICE_FAIL1")))
	require.Equal(t, "Aawaz samajh nahi aayi. Kripya phir se voice note bhejein.", sender.lastText())
	require.NoError(t, h.Process(ctx, audioTask("wamid.VOICE_FAIL2")))
	require.Equal(t, "Aawaz samajh nahi aayi. Kripya phir se voice note bhejein.", sender.lastText())
	require.NoError(t, h.Process(ctx, audioTask("wamid.VOICE_FAIL3")))
	require.Contains(t, sender.lastText(), "3 baar samajh nahi paaye")
	require.Equal(t, 3, sender.count())
	require.Equal(t, 0, processor.callCount(), "a failed transcript must never reach the engine")
	require.Equal(t, []string{parentID}, failures.parents)
}

func TestWorker_RejectedVoiceRepliesWithoutRetrying(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	sender := &fakeSender{}
	h := worker.NewHandler(worker.Options{
		Store:     store.NewStore(pool),
		Processor: processor,
		Resolver:  fakeResolver{"+919812345678": userID},
		Sender:    sender,
		Voice:     &fakeVoice{err: fmt.Errorf("%w: 121s too long", voice.ErrRejected)},
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})

	require.NoError(t, h.Process(ctx, audioTask("wamid.VOICE_LONG")))
	require.Equal(t, 1, sender.count())
	require.Equal(t, 0, processor.callCount())
	require.Equal(t, "done", workerJobState(t, pool, jobs.MessageJobKey("wamid.VOICE_LONG")))
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM voice_attempts"))
}

// A redelivery after the decision committed but before the child's
// acknowledgement was sent must replay the stored outcome. The approval is
// decided once, the parent is notified once, and the child receives the same
// reply on the retry.
func TestWorker_ChildDecisionReplaysAfterSendFailure(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	parentID := testutil.CreateUser(t, pool, "+919800000011", "parent")
	childID := testutil.CreateUser(t, pool, "+919800000012", "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		"INSERT INTO conversations (user_id, state, context) VALUES ($1, 'awaiting_approval', '{}')",
		parentID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		"INSERT INTO approvals (user_id, child_id, order_snapshot, reason, short_code, expires_at) "+
			"VALUES ($1, $2, $3, 'safety', 'CRASH1', now() + interval '15 minutes')",
		parentID, childID, `{"pickup":"Home","drop":"Temple","request_id":"req-1"}`)
	require.NoError(t, err)

	notifier := &conversation.FakeNotifier{}
	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, notifier, nil)
	sender := &fakeSender{}
	h := worker.NewHandler(worker.Options{
		Store:     store.NewStore(pool),
		Processor: &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) { return conversation.Reply{}, nil }},
		Resolver:  fakeRoleResolver{userID: childID, role: "child"},
		Sender:    sender,
		Approvals: engine,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})
	task := textTask("wamid.CHILD_CRASH", "APPROVE CRASH1")
	task.From = "919800000012"

	sender.setError(errors.New("graph temporarily unavailable"))
	require.Error(t, h.Process(ctx, task))

	var status string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT status FROM approvals WHERE short_code = 'CRASH1'").Scan(&status))
	require.Equal(t, "approved", status, "the decision commits even when the reply fails")
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM approval_turns WHERE message_id = 'wamid.CHILD_CRASH'"))
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM approval_turns WHERE message_id = 'wamid.CHILD_CRASH' AND delivered_at IS NULL"))
	require.Len(t, notifier.Messages, 1, "the parent must be notified exactly once")

	sender.setError(nil)
	require.NoError(t, h.Process(ctx, task))
	require.Equal(t, 1, sender.count())
	require.Equal(t, "Approved. The parent will confirm the ride.", sender.lastText())
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM approval_turns WHERE message_id = 'wamid.CHILD_CRASH' AND delivered_at IS NOT NULL"))
	require.Len(t, notifier.Messages, 1, "replaying must not notify the parent again")

	// A duplicate delivery of the already-completed message sends nothing.
	require.NoError(t, h.Process(ctx, task))
	require.Equal(t, 1, sender.count())
	require.Len(t, notifier.Messages, 1)
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM orders"))
}

// Every rejected approval input gets one safe reply and leaves the approval
// undecided. Wrong-family, unknown, expired and already-decided codes are all
// covered because each takes a different guard in DecideApproval.
func TestWorker_RejectedApprovalInputsChangeNothing(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	parentID := testutil.CreateUser(t, pool, "+919800000021", "parent")
	childID := testutil.CreateUser(t, pool, "+919800000022", "child")
	otherParentID := testutil.CreateUser(t, pool, "+919800000023", "parent")
	otherChildID := testutil.CreateUser(t, pool, "+919800000024", "child")
	for _, link := range [][2]string{{childID, parentID}, {otherChildID, otherParentID}} {
		_, err := pool.Exec(ctx,
			"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
			link[0], link[1])
		require.NoError(t, err)
	}
	_, err := pool.Exec(ctx,
		"INSERT INTO conversations (user_id, state, context) VALUES ($1, 'awaiting_approval', '{}')",
		parentID)
	require.NoError(t, err)

	for _, row := range []struct {
		parent, child, status, code string
		expires                     string
	}{
		{otherParentID, otherChildID, "pending", "WGFAM1", "now() + interval '15 minutes'"},
		{parentID, childID, "pending", "OTHER1", "now() + interval '15 minutes'"},
		{parentID, childID, "approved", "DONE01", "now() + interval '15 minutes'"},
	} {
		_, err := pool.Exec(ctx,
			"INSERT INTO approvals (user_id, child_id, order_snapshot, reason, status, short_code, expires_at) "+
				"VALUES ($1, $2, '{}', 'safety', $3, $4, "+row.expires+")",
			row.parent, row.child, row.status, row.code)
		require.NoError(t, err)
	}
	_, err = pool.Exec(ctx,
		"INSERT INTO approvals (created_at, user_id, child_id, order_snapshot, reason, short_code, expires_at) "+
			"VALUES (now() - interval '20 minutes', $1, $2, '{}', 'safety', 'OLD001', now() - interval '5 minutes')",
		parentID, childID)
	require.NoError(t, err)

	notifier := &conversation.FakeNotifier{}
	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, notifier, nil)
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	sender := &fakeSender{}
	h := worker.NewHandler(worker.Options{
		Store:     store.NewStore(pool),
		Processor: processor,
		Resolver:  fakeRoleResolver{userID: childID, role: "child"},
		Sender:    sender,
		Approvals: engine,
		Log:       discardLogger(),
		JobLease:  time.Minute,
	})

	cases := []struct{ id, text string }{
		{"wamid.REJECT1", "APPROVE WGFAM1"}, // another family's live code
		{"wamid.REJECT2", "APPROVE NOPE99"}, // no such code
		{"wamid.REJECT3", "APPROVE DONE01"}, // already approved
		{"wamid.REJECT4", "APPROVE OLD001"}, // expired
	}
	for _, tc := range cases {
		task := textTask(tc.id, tc.text)
		task.From = "919800000022"
		require.NoError(t, h.Process(ctx, task))
		require.Equal(t, "This approval code is not valid or has expired. Nothing was changed.", sender.lastText())
	}

	require.Equal(t, len(cases), sender.count())
	require.Equal(t, 0, processor.callCount())
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM orders"))
	require.Equal(t, "pending", approvalStatus(t, pool, "WGFAM1"))
	require.Equal(t, "pending", approvalStatus(t, pool, "OTHER1"))
	require.Equal(t, "approved", approvalStatus(t, pool, "DONE01"))
	require.NotEqual(t, "approved", approvalStatus(t, pool, "OLD001"))
	require.NotEqual(t, "denied", approvalStatus(t, pool, "OLD001"))
	for _, msg := range notifier.Messages {
		require.NotContains(t, msg.Text, "Kya yeh sahi hai", "a rejected input must not ask the parent to confirm")
	}
}

func approvalStatus(t *testing.T, pool *pgxpool.Pool, code string) string {
	t.Helper()
	var status string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT status FROM approvals WHERE short_code = $1", code).Scan(&status))
	return status
}

func TestWorker_DeadLetterAuditDoesNotContainMessageText(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const secretText = "my secret destination is the temple"
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{}, jobs.Permanent(errors.New("bad job"))
	}}
	h := newHandler(t, pool, processor, &fakeSender{})
	task := textTask("wamid.NOTEXT1", secretText)

	require.NoError(t, h.Process(ctx, task))

	var details []byte
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT details FROM audit_log WHERE action = 'job_dead_letter' AND entity_id = $1",
		jobs.MessageJobKey(task.MessageID)).Scan(&details))
	require.NotContains(t, string(details), secretText)

	var apology []byte
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT payload FROM message_outbox WHERE dedup_key = $1",
		jobs.ApologyJobKey(task.MessageID)).Scan(&apology))
	require.NotContains(t, string(apology), secretText)
}
