//go:build integration

package safety

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := "postgres://parentbot:parentbot@127.0.0.1:5432/parentbot_test?sslmode=disable"
	if v := os.Getenv("TEST_DATABASE_URL"); v != "" {
		dsn = v
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	require.NoError(t, pool.Ping(context.Background()))
	return pool
}

func cleanDB(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"booking_requests", "orders", "approvals", "processed_messages", "conversations", "limits", "saved_places", "family_links", "users"} {
		_, err := pool.Exec(ctx, "TRUNCATE TABLE "+table+" CASCADE")
		require.NoError(t, err)
	}
}

func mustCreateUser(t *testing.T, pool *pgxpool.Pool, phone, role string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	err := pool.QueryRow(ctx, "INSERT INTO users (phone, role, language) VALUES ($1, $2, 'hi') RETURNING id::text", phone, role).Scan(&id)
	require.NoError(t, err)
	return id
}

func TestSafety_KillSwitch(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000001", "parent")

	// Set kill switch on.
	pool.Exec(ctx, "INSERT INTO limits (user_id, kill_switch) VALUES ($1, true)", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: time.Now(),
	})
	require.Equal(t, SafetyDeny, decision.Type)
	require.Equal(t, "kill_switch", decision.Reason)
}

func TestSafety_AllowedHours(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000002", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id, allowed_hours_start, allowed_hours_end) VALUES ($1, 6, 22)", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	// Within hours (10:00) -> allow (assuming other rules pass).
	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: now,
	})
	// Per-ride cap: 10000 <= 50000, daily cap: 10000 <= 150000, so should be allow
	// unless destination is unsaved. Let's check.
	t.Logf("decision: %v %s", decision.Type, decision.Reason)

	// Outside hours (23:00) -> needs approval.
	now2 := time.Date(2026, 1, 15, 23, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision2 := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: now2,
	})
	require.Equal(t, SafetyNeedsApproval, decision2.Type)
	require.Equal(t, "outside_hours", decision2.Reason)
}

func TestSafety_PerRideCap(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000003", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id, per_ride_cap_paise) VALUES ($1, 50000)", userID)
	// Add saved places so destination check passes.
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	// Exactly at cap -> allowed.
	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 50000,
		Now: now,
	})
	require.Equal(t, SafetyAllow, decision.Type)

	// One paisa over -> denied.
	decision2 := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 50001,
		Now: now,
	})
	require.Equal(t, SafetyDeny, decision2.Type)
	require.Equal(t, "per_ride_cap", decision2.Reason)
}

func TestSafety_DailyCap(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000004", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id, daily_cap_paise) VALUES ($1, 100000)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	// Add an existing order today.
	pool.Exec(ctx, "INSERT INTO orders (user_id, type, status, amount_paise, idempotency_key) VALUES ($1, 'ride', 'completed', 60000, 'k1')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	// 60000 + 30000 = 90000 <= 100000 -> allowed.
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 30000,
		Now: now,
	})
	require.Equal(t, SafetyAllow, decision.Type)

	// 60000 + 50000 = 110000 > 100000 -> denied.
	decision2 := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 50000,
		Now: now,
	})
	require.Equal(t, SafetyDeny, decision2.Type)
	require.Equal(t, "daily_cap", decision2.Reason)
}

func TestSafety_DailyCapExcludesCancelledFailed(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000005", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id, daily_cap_paise) VALUES ($1, 100000)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	// Cancelled and failed orders should not count.
	pool.Exec(ctx, "INSERT INTO orders (user_id, type, status, amount_paise, idempotency_key) VALUES ($1, 'ride', 'cancelled', 80000, 'k1')", userID)
	pool.Exec(ctx, "INSERT INTO orders (user_id, type, status, amount_paise, idempotency_key) VALUES ($1, 'ride', 'failed', 80000, 'k2')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	// Only 0 spent (cancelled+failed excluded), so 50000 should be allowed.
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 50000,
		Now: now,
	})
	require.Equal(t, SafetyAllow, decision.Type)
}

func TestSafety_UnsavedDestination(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000006", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id) VALUES ($1)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	// "airport" is not a saved place -> needs approval.
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "airport", FarePaise: 10000,
		Now: now,
	})
	require.Equal(t, SafetyNeedsApproval, decision.Type)
	require.Equal(t, "unknown_destination", decision.Reason)

	// "unknown_place" is also not saved -> needs approval.
	decision2 := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "unknown_place", FarePaise: 10000,
		Now: now,
	})
	require.Equal(t, SafetyNeedsApproval, decision2.Type)
	require.Equal(t, "unknown_destination", decision2.Reason)
}

func TestSafety_MissingLimitsDefaults(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000007", "parent")

	// No limits row. Should use defaults.
	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	// Default per-ride cap is 50000. 60000 should be denied.
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 60000,
		Now: now,
	})
	require.Equal(t, SafetyDeny, decision.Type)
	require.Equal(t, "per_ride_cap", decision.Reason)
}

func TestSafety_FailClosed(t *testing.T) {
	// A nil store should cause a deny, not a panic or allow.
	checker := NewChecker(nil, RealClock{}, DefaultConfig())
	decision := checker.Check(context.Background(), SafetyRequest{
		UserID: "nonexistent", Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
	})
	require.Equal(t, SafetyDeny, decision.Type)
	require.Equal(t, "safety_check_failed", decision.Reason)
}

func TestSafety_CrossMidnightHours(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000008", "parent")

	// Window 22:00-06:00 (crosses midnight).
	pool.Exec(ctx, "INSERT INTO limits (user_id, allowed_hours_start, allowed_hours_end) VALUES ($1, 22, 6)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	// 23:00 should be allowed (within 22-6).
	now := time.Date(2026, 1, 15, 23, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: now,
	})
	require.Equal(t, SafetyAllow, decision.Type)

	// 12:00 should need approval (outside 22-6).
	now2 := time.Date(2026, 1, 15, 12, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision2 := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: now2,
	})
	require.Equal(t, SafetyNeedsApproval, decision2.Type)
	require.Equal(t, "outside_hours", decision2.Reason)
}

func TestSafety_EqualHoursNoRestriction(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000009", "parent")

	// Equal start and end means no restriction.
	pool.Exec(ctx, "INSERT INTO limits (user_id, allowed_hours_start, allowed_hours_end) VALUES ($1, 10, 10)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	now := time.Date(2026, 1, 15, 3, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: now,
	})
	require.Equal(t, SafetyAllow, decision.Type)
}

func TestSafety_UnknownFareSkipsPerRideCap(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000010", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id, per_ride_cap_paise) VALUES ($1, 1000)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	// Fare unknown (0) -> skip per-ride cap, but daily booking count check applies.
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 0,
		Now: now,
	})
	// Should not be denied for per_ride_cap since fare is unknown.
	if decision.Reason == "per_ride_cap" {
		t.Error("per-ride cap should be skipped when fare is unknown")
	}
}

func TestSafety_TooManyBookings(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000012", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id, daily_cap_paise) VALUES ($1, 1000000)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	// 5 rides today: the 6th ride is still allowed.
	for i := 0; i < 5; i++ {
		pool.Exec(ctx, "INSERT INTO orders (user_id, type, status, amount_paise, idempotency_key, created_at) VALUES ($1, 'ride', 'completed', 1000, $2, $3)", userID, "key-"+string(rune('a'+i)), now.Add(-time.Hour))
	}
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 1000,
		Now: now, RequestID: "req-6",
	})
	require.Equal(t, SafetyAllow, decision.Type)

	// 6 rides today: the 7th ride needs approval (>= 6).
	pool.Exec(ctx, "INSERT INTO orders (user_id, type, status, amount_paise, idempotency_key, created_at) VALUES ($1, 'ride', 'completed', 1000, 'key-f', $2)", userID, now.Add(-time.Hour))
	decision = checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 1000,
		Now: now, RequestID: "req-7",
	})
	require.Equal(t, SafetyNeedsApproval, decision.Type)
	require.Equal(t, "too_many_bookings", decision.Reason)
}

func TestSafety_RapidBookings(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000013", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id) VALUES ($1)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	// One prior request in the window: the 2nd request is allowed.
	pool.Exec(ctx, "INSERT INTO booking_requests (user_id, request_id, created_at) VALUES ($1, 'r1', $2)", userID, now.Add(-5*time.Minute))
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 1000,
		Now: now, RequestID: "r2",
	})
	require.Equal(t, SafetyAllow, decision.Type)

	// Two prior requests in the window: the 3rd request needs approval (>= 2).
	pool.Exec(ctx, "INSERT INTO booking_requests (user_id, request_id, created_at) VALUES ($1, 'r2', $2)", userID, now.Add(-2*time.Minute))
	decision = checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 1000,
		Now: now, RequestID: "r3",
	})
	require.Equal(t, SafetyNeedsApproval, decision.Type)
	require.Equal(t, "rapid_bookings", decision.Reason)
}

func TestSafety_ISTDayBoundary(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+91980000014", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id, daily_cap_paise, allowed_hours_start, allowed_hours_end) VALUES ($1, 100000, 10, 10)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	// Spend at 23:59 IST (counts toward that day).
	ist := time.FixedZone("IST", 5*3600+1800)
	day1 := time.Date(2026, 1, 15, 23, 59, 0, 0, ist)
	pool.Exec(ctx, "INSERT INTO orders (user_id, type, status, amount_paise, idempotency_key, created_at) VALUES ($1, 'ride', 'completed', 60000, 'd1', $2)", userID, day1)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	// At 00:01 IST next day, spend should be 0 -> allowed.
	day2 := time.Date(2026, 1, 16, 0, 1, 0, 0, ist)
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 50000,
		Now: day2,
	})
	require.Equal(t, SafetyAllow, decision.Type)

	// At 23:59 IST same day, spend should include the 60000 -> denied if over cap.
	decision2 := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 50000,
		Now: day1,
	})
	require.Equal(t, SafetyDeny, decision2.Type)
	require.Equal(t, "daily_cap", decision2.Reason)
}
func TestSafety_FailClosedOnCancelledContext(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+919800000099", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id) VALUES ($1)", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'mandir', 'Temple Rd')", userID)
	pool.Exec(ctx, "INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", userID)

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	// Cancelled context.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision := checker.Check(cancelledCtx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: now,
	})
	require.Equal(t, SafetyDeny, decision.Type)
	require.Equal(t, "safety_check_failed", decision.Reason)
}

func TestSafety_FailClosedOnClosedPool(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	userID := mustCreateUser(t, pool, "+919800000100", "parent")

	pool.Exec(ctx, "INSERT INTO limits (user_id) VALUES ($1)", userID)

	// Close the pool to simulate DB failure.
	pool.Close()

	checker := NewChecker(store.NewStore(pool), RealClock{}, DefaultConfig())

	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	decision := checker.Check(ctx, SafetyRequest{
		UserID: userID, Pickup: "ghar", Drop: "mandir", FarePaise: 10000,
		Now: now,
	})
	require.Equal(t, SafetyDeny, decision.Type)
	require.Equal(t, "safety_check_failed", decision.Reason)
}
func TestSafety_ApprovalDoesNotOverrideDenyReasons(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := mustCreateUser(t, pool, "+91980000001", "parent")

	// Set per-ride cap very low.
	pool.Exec(ctx, "INSERT INTO limits (user_id, per_ride_cap_paise, daily_cap_paise) VALUES ($1, 1, 100000) ON CONFLICT (user_id) DO UPDATE SET per_ride_cap_paise = 1, daily_cap_paise = 100000", parentID)

	clock := RealClock{}
	checker := NewChecker(store.NewStore(pool), clock, DefaultConfig())

	// Create an approval that matches.
	approval := &Approval{
		Status:    "approved",
		Pickup:    "Home",
		Drop:      "Airport",
		RequestID: "req-1",
		ExpiresAt: time.Now().Add(15 * time.Minute),
	}

	// per_ride_cap: fare=100 > cap=1 -> deny even with approval.
	decision := checker.Check(ctx, SafetyRequest{
		UserID:    parentID,
		Pickup:    "Home",
		Drop:      "Airport",
		FarePaise: 100,
		Now:       time.Now(),
		RequestID: "req-1",
		Approval:  approval,
	})
	require.Equal(t, SafetyDeny, decision.Type)
	require.Equal(t, "per_ride_cap", decision.Reason)

	// daily_cap: set daily spend high, per-ride cap high enough.
	pool.Exec(ctx, "UPDATE limits SET per_ride_cap_paise = 100000 WHERE user_id = $1", parentID)
	pool.Exec(ctx, "INSERT INTO orders (user_id, type, status, pickup, drop_location, amount_paise, idempotency_key) VALUES ($1, 'ride', 'booked', 'Home', 'Airport', 99999, 'test-key')", parentID)

	decision2 := checker.Check(ctx, SafetyRequest{
		UserID:    parentID,
		Pickup:    "Home",
		Drop:      "Airport",
		FarePaise: 100,
		Now:       time.Now(),
		RequestID: "req-1",
		Approval:  approval,
	})
	require.Equal(t, SafetyDeny, decision2.Type)
	require.Equal(t, "daily_cap", decision2.Reason)

	// kill_switch: turn on kill switch.
	pool.Exec(ctx, "UPDATE limits SET kill_switch = true WHERE user_id = $1", parentID)

	decision3 := checker.Check(ctx, SafetyRequest{
		UserID:    parentID,
		Pickup:    "Home",
		Drop:      "Airport",
		FarePaise: 0,
		Now:       time.Now(),
		RequestID: "req-1",
		Approval:  approval,
	})
	require.Equal(t, SafetyDeny, decision3.Type)
	require.Equal(t, "kill_switch", decision3.Reason)
}
