//go:build integration

package worker_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/identity"
	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/ankitnegi-dev/Sahayak/internal/worker"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// roleResolver maps a verified phone to one user and role. Unlike the
// approval-specific fake in handler_integration_test.go it can route parent
// and child calls through the same handler in one scenario.
type roleResolver map[string]struct {
	userID string
	role   string
}

func (r roleResolver) ResolveUser(_ context.Context, phone string) (string, string, error) {
	entry, ok := r[phone]
	if !ok {
		return "", "", identity.ErrUnknownSender
	}
	return entry.userID, entry.role, nil
}

type fixedClock struct {
	now time.Time
}

func (c fixedClock) Now() time.Time { return c.now }

func newApprovalGuardHandler(
	pool *pgxpool.Pool,
	resolver worker.Resolver,
	processor worker.Processor,
	approvals worker.ApprovalDecider,
	sender worker.Sender,
	now func() time.Time,
) *worker.Handler {
	return worker.NewHandler(worker.Options{
		Store:     store.NewStore(pool),
		Processor: processor,
		Resolver:  resolver,
		Sender:    sender,
		Approvals: approvals,
		Log:       discardLogger(),
		JobLease:  time.Minute,
		Now:       now,
	})
}

// insertApprovalFixture creates the conversation row and pending approval a
// child needs to attempt a decision.
func insertApprovalFixture(t *testing.T, pool *pgxpool.Pool, parentID, childID, code string, expiresAt time.Time) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx,
		`INSERT INTO conversations (user_id, state, context)
		 VALUES ($1, 'awaiting_approval', '{"pickup":"Home","drop":"Airport","request_id":"req-1"}')
		 ON CONFLICT (user_id) DO UPDATE SET state = EXCLUDED.state, context = EXCLUDED.context`,
		parentID)
	require.NoError(t, err)
	// Keep created_at before expires_at so the fixture also works with the
	// fixed test clock used by the expiry case.
	_, err = pool.Exec(ctx,
		`INSERT INTO approvals (user_id, child_id, order_snapshot, reason, short_code, created_at, expires_at)
		 VALUES ($1, $2, '{"pickup":"Home","drop":"Airport","request_id":"req-1"}', 'safety', $3, $4, $5)`,
		parentID, childID, code, expiresAt.Add(-15*time.Minute), expiresAt)
	require.NoError(t, err)
}

// A parent may know the code, but the verified parent role must never decide
// its own request. The guard runs before the conversation engine.
func TestWorker_ParentCannotApproveByWhatsApp(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const parentPhone = "+919800000101"
	const childPhone = "+919800000102"
	parentID := testutil.CreateUser(t, pool, parentPhone, "parent")
	childID := testutil.CreateUser(t, pool, childPhone, "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)
	insertApprovalFixture(t, pool, parentID, childID, "PARENT1", time.Now().UTC().Add(15*time.Minute))

	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, &conversation.FakeNotifier{}, nil)
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		return conversation.Reply{Text: "ENGINE REACHED"}, nil
	}}
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool,
		roleResolver{parentPhone: {userID: parentID, role: "parent"}},
		processor, engine, sender, nil)

	task := textTask("wamid.PARENT_APPROVE", "APPROVE PARENT1")
	task.From = parentPhone
	require.NoError(t, h.Process(ctx, task))

	require.Equal(t, 1, sender.count())
	require.Equal(t, "Only a linked family member can approve a ride. Nothing was changed.", sender.lastText())
	require.Equal(t, "pending", approvalStatus(t, pool, "PARENT1"))
	require.Equal(t, 0, processor.callCount(), "a parent approval command must not reach the engine")
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM orders"))
}

// A revoked family link is not an active link, even when the approval row still
// names that child as the approver.
func TestWorker_RevokedFamilyLinkCannotApprove(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const parentPhone = "+919800000111"
	const childPhone = "+919800000112"
	parentID := testutil.CreateUser(t, pool, parentPhone, "parent")
	childID := testutil.CreateUser(t, pool, childPhone, "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'revoked')",
		childID, parentID)
	require.NoError(t, err)
	insertApprovalFixture(t, pool, parentID, childID, "REVOKE1", time.Now().UTC().Add(15*time.Minute))

	notifier := &conversation.FakeNotifier{}
	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, notifier, nil)
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool,
		roleResolver{childPhone: {userID: childID, role: "child"}},
		engine, engine, sender, nil)

	task := textTask("wamid.REVOKED_APPROVE", "APPROVE REVOKE1")
	task.From = childPhone
	require.NoError(t, h.Process(ctx, task))

	require.Equal(t, 1, sender.count())
	require.Equal(t, "This approval code is not valid or has expired. Nothing was changed.", sender.lastText())
	require.Equal(t, "pending", approvalStatus(t, pool, "REVOKE1"))
	require.Empty(t, notifier.Messages, "the parent must not be told a revoked link decided")
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM orders"))
}

// A child who is actively linked to another parent cannot decide this family's
// code.
func TestWorker_OtherFamilyCodeCannotApprove(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const parentPhone = "+919800000121"
	const childPhone = "+919800000122"
	const otherParentPhone = "+919800000123"
	const otherChildPhone = "+919800000124"
	parentID := testutil.CreateUser(t, pool, parentPhone, "parent")
	childID := testutil.CreateUser(t, pool, childPhone, "child")
	otherParentID := testutil.CreateUser(t, pool, otherParentPhone, "parent")
	otherChildID := testutil.CreateUser(t, pool, otherChildPhone, "child")
	for _, link := range [][2]string{{childID, parentID}, {otherChildID, otherParentID}} {
		_, err := pool.Exec(ctx,
			"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
			link[0], link[1])
		require.NoError(t, err)
	}
	insertApprovalFixture(t, pool, parentID, childID, "FAMILY1", time.Now().UTC().Add(15*time.Minute))

	notifier := &conversation.FakeNotifier{}
	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, notifier, nil)
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool,
		roleResolver{otherChildPhone: {userID: otherChildID, role: "child"}},
		engine, engine, sender, nil)

	task := textTask("wamid.OTHER_FAMILY_APPROVE", "APPROVE FAMILY1")
	task.From = otherChildPhone
	require.NoError(t, h.Process(ctx, task))

	require.Equal(t, 1, sender.count())
	require.Equal(t, "This approval code is not valid or has expired. Nothing was changed.", sender.lastText())
	require.Equal(t, "pending", approvalStatus(t, pool, "FAMILY1"))
	require.Empty(t, notifier.Messages)
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM orders"))
}

// The expiry guard rejects a code whose expires_at is already in the past and
// records it as expired instead of approving it.
func TestWorker_ExpiredCodeCannotApprove(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const parentPhone = "+919800000131"
	const childPhone = "+919800000132"
	parentID := testutil.CreateUser(t, pool, parentPhone, "parent")
	childID := testutil.CreateUser(t, pool, childPhone, "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)

	clock := fixedClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	insertApprovalFixture(t, pool, parentID, childID, "OLD001", clock.now.Add(-5*time.Minute))

	notifier := &conversation.FakeNotifier{}
	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, notifier, clock)
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool,
		roleResolver{childPhone: {userID: childID, role: "child"}},
		engine, engine, sender, clock.Now)

	task := textTask("wamid.EXPIRED_APPROVE", "APPROVE OLD001")
	task.From = childPhone
	require.NoError(t, h.Process(ctx, task))

	require.Equal(t, 1, sender.count())
	require.Equal(t, "This approval code is not valid or has expired. Nothing was changed.", sender.lastText())
	require.Equal(t, "expired", approvalStatus(t, pool, "OLD001"))
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM orders"))
	require.Len(t, notifier.Messages, 1)
	require.Equal(t, "Approval expired. Please try again.", notifier.Messages[0].Text)
}

// An approval obtained while the switch was off does not survive the switch
// being turned on. The booking-time safety re-check must run again.
func TestWorker_KillSwitchAfterApprovalDeniesAtBooking(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const parentPhone = "+919800000141"
	const childPhone = "+919800000142"
	parentID := testutil.CreateUser(t, pool, parentPhone, "parent")
	childID := testutil.CreateUser(t, pool, childPhone, "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", parentID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)

	clock := fixedClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	booker := &conversation.FakeBooker{}
	notifier := &conversation.FakeNotifier{}
	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, booker,
		safety.NewChecker(store.NewStore(pool), clock, safety.DefaultConfig()), notifier, clock)
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool,
		roleResolver{
			parentPhone: {userID: parentID, role: "parent"},
			childPhone:  {userID: childID, role: "child"},
		},
		engine, engine, sender, clock.Now)

	parentTask := textTask("wamid.KILL_PARENT_ASK", "ghar se IGI Airport Terminal 3")
	parentTask.From = parentPhone
	require.NoError(t, h.Process(ctx, parentTask))

	var code string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT short_code FROM approvals WHERE user_id = $1 AND status = 'pending'", parentID).Scan(&code))
	require.NotEmpty(t, code)
	require.Len(t, notifier.Approvals, 1)

	childTask := textTask("wamid.KILL_CHILD_APPROVE", "APPROVE "+code)
	childTask.From = childPhone
	require.NoError(t, h.Process(ctx, childTask))
	require.Equal(t, "approved", approvalStatus(t, pool, code))
	require.Equal(t, "Approved. The parent will confirm the ride.", sender.lastText())

	_, err = pool.Exec(ctx,
		"INSERT INTO limits (user_id, kill_switch) VALUES ($1, true) "+
			"ON CONFLICT (user_id) DO UPDATE SET kill_switch = true", parentID)
	require.NoError(t, err)

	confirmTask := textTask("wamid.KILL_PARENT_CONFIRM", "haan")
	confirmTask.From = parentPhone
	require.NoError(t, h.Process(ctx, confirmTask))

	require.Contains(t, sender.lastText(), "band kar di")
	require.Equal(t, 0, booker.BookCalls, "a kill-switched booking must not reach the provider")
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM orders WHERE user_id = $1", parentID))
}

// Five wrong codes inside the window exhaust one sender's attempts. Even the
// correct code is then refused until the window elapses; a fresh code works
// afterwards and clears the counter.
func TestWorker_WrongApprovalCodeIsRateLimited(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	const parentPhone = "+919800000151"
	const childPhone = "+919800000152"
	parentID := testutil.CreateUser(t, pool, parentPhone, "parent")
	childID := testutil.CreateUser(t, pool, childPhone, "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)

	clock := fixedClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	insertApprovalFixture(t, pool, parentID, childID, "GOOD01", clock.now.Add(15*time.Minute))

	engine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, &conversation.FakeNotifier{}, clock)
	sender := &fakeSender{}
	h := newApprovalGuardHandler(pool,
		roleResolver{childPhone: {userID: childID, role: "child"}},
		engine, engine, sender, clock.Now)

	for i := 1; i <= 5; i++ {
		task := textTask(fmt.Sprintf("wamid.WRONG_%d", i), fmt.Sprintf("APPROVE BAD%04d", i))
		task.From = childPhone
		require.NoError(t, h.Process(ctx, task))
		require.Equal(t, "This approval code is not valid or has expired. Nothing was changed.", sender.lastText())
	}

	require.Equal(t, 5, sender.count())
	require.Equal(t, "pending", approvalStatus(t, pool, "GOOD01"))
	require.Equal(t, 5, count(t, pool,
		"SELECT failures FROM approval_attempts WHERE phone = $1", childPhone))
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM approval_turns"))

	// The correct code is refused while the sender is limited and never
	// reaches the engine, so no decision marker exists.
	limitedTask := textTask("wamid.CORRECT_WHILE_LIMITED", "APPROVE GOOD01")
	limitedTask.From = childPhone
	require.NoError(t, h.Process(ctx, limitedTask))
	require.Equal(t, 6, sender.count())
	require.Equal(t, "Too many incorrect approval codes. Please wait 15 minutes and try again.", sender.lastText())
	require.Equal(t, "pending", approvalStatus(t, pool, "GOOD01"))
	require.Equal(t, 0, count(t, pool, "SELECT count(*) FROM approval_turns"))

	// After the window, a new code is not blocked by the old failures.
	later := fixedClock{now: clock.now.Add(16 * time.Minute)}
	freshExpiry := later.now.Add(15 * time.Minute)
	_, err = pool.Exec(ctx,
		`INSERT INTO approvals (user_id, child_id, order_snapshot, reason, short_code, created_at, expires_at)
		 VALUES ($1, $2, '{"pickup":"Home","drop":"Airport","request_id":"req-1"}', 'safety', 'FRESH1', $3, $4)`,
		parentID, childID, later.now, freshExpiry)
	require.NoError(t, err)

	laterEngine := conversation.NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &conversation.FakeBooker{},
		&conversation.PermissiveSafety{}, &conversation.FakeNotifier{}, later)
	laterHandler := newApprovalGuardHandler(pool,
		roleResolver{childPhone: {userID: childID, role: "child"}},
		laterEngine, laterEngine, sender, later.Now)

	freshTask := textTask("wamid.FRESH_APPROVE", "APPROVE FRESH1")
	freshTask.From = childPhone
	require.NoError(t, laterHandler.Process(ctx, freshTask))

	require.Equal(t, "Approved. The parent will confirm the ride.", sender.lastText())
	require.Equal(t, "approved", approvalStatus(t, pool, "FRESH1"))
	require.Equal(t, 0, count(t, pool,
		"SELECT failures FROM approval_attempts WHERE phone = $1", childPhone))
	require.Equal(t, 1, count(t, pool, "SELECT count(*) FROM approval_turns"))
}
