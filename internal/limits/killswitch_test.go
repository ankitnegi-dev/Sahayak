//go:build integration

package limits

import (
	"context"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/stretchr/testify/require"
)

func TestKillSwitch_NoLimitsRowCreatesDefaults(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	userID := createUser(t, pool, "+91980000001", "parent")

	row, err := SetKillSwitch(ctx, store.NewStore(pool), userID, true)
	require.NoError(t, err)
	require.True(t, row.KillSwitch)

	defaults := safety.DefaultConfig()
	require.Equal(t, defaults.DefaultPerRideCapPaise, row.PerRideCapPaise)
	require.Equal(t, defaults.DefaultDailyCapPaise, row.DailyCapPaise)
	require.EqualValues(t, defaults.DefaultAllowedHoursStart, row.AllowedHoursStart)
	require.EqualValues(t, defaults.DefaultAllowedHoursEnd, row.AllowedHoursEnd)

	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM limits WHERE user_id = $1", userID).Scan(&count))
	require.Equal(t, 1, count)
}

func TestKillSwitch_FirstSafetyCheckDeniesWithSwitchMessage(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := createParent(t, pool, "+91980000001", map[string]string{
		"ghar": "Home", "mandir": "Temple",
	})
	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}

	_, err := SetKillSwitch(ctx, store.NewStore(pool), parentID, true)
	require.NoError(t, err)

	engine := testEngine(t, pool, clock)
	reply, err := engine.Handle(ctx, parentID, "ghar se mandir")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "band kar di")
	require.NotContains(t, reply.Text, "pooch raha hoon", "must not ask the family when the switch denies")

	var state string
	require.NoError(t, pool.QueryRow(ctx, "SELECT state FROM conversations WHERE user_id = $1", parentID).Scan(&state))
	require.Equal(t, "idle", state)

	var orders, approvals int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE user_id = $1", parentID).Scan(&orders))
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM approvals WHERE user_id = $1", parentID).Scan(&approvals))
	require.Equal(t, 0, orders)
	require.Equal(t, 0, approvals)
}

func TestKillSwitch_OffAllowsBooking(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := createParent(t, pool, "+91980000001", map[string]string{
		"ghar": "Home", "mandir": "Temple",
	})
	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	s := store.NewStore(pool)

	_, err := SetKillSwitch(ctx, s, parentID, true)
	require.NoError(t, err)
	_, err = SetKillSwitch(ctx, s, parentID, false)
	require.NoError(t, err)

	engine := testEngine(t, pool, clock)
	reply, err := engine.Handle(ctx, parentID, "ghar se mandir")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "Kya yeh sahi hai?")
	reply, err = engine.Handle(ctx, parentID, "haan")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "book ho gaya")

	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE user_id = $1", parentID).Scan(&count))
	require.Equal(t, 1, count)
}

func TestKillSwitch_SetTwiceLeavesOneRow(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	userID := createUser(t, pool, "+91980000001", "parent")
	s := store.NewStore(pool)

	_, err := SetKillSwitch(ctx, s, userID, true)
	require.NoError(t, err)
	row, err := SetKillSwitch(ctx, s, userID, true)
	require.NoError(t, err)
	require.True(t, row.KillSwitch)

	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM limits WHERE user_id = $1", userID).Scan(&count))
	require.Equal(t, 1, count)
}

func TestKillSwitch_CustomLimitsUnchanged(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	userID := createUser(t, pool, "+91980000001", "parent")
	_, err := pool.Exec(ctx,
		"INSERT INTO limits (user_id, per_ride_cap_paise, daily_cap_paise, allowed_hours_start, allowed_hours_end, kill_switch) VALUES ($1, 100000, 500000, 8, 20, false)",
		userID)
	require.NoError(t, err)

	s := store.NewStore(pool)
	_, err = SetKillSwitch(ctx, s, userID, true)
	require.NoError(t, err)
	row, err := SetKillSwitch(ctx, s, userID, false)
	require.NoError(t, err)

	require.False(t, row.KillSwitch)
	require.EqualValues(t, 100000, row.PerRideCapPaise)
	require.EqualValues(t, 500000, row.DailyCapPaise)
	require.EqualValues(t, 8, row.AllowedHoursStart)
	require.EqualValues(t, 20, row.AllowedHoursEnd)

	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM limits WHERE user_id = $1", userID).Scan(&count))
	require.Equal(t, 1, count)
}

func TestKillSwitch_ApprovalCannotOverride(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := createParent(t, pool, "+91980000001", map[string]string{"ghar": "Home"})
	childID := createChildLink(t, pool, parentID, "+91980000002")
	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	engine := testEngine(t, pool, clock)

	_, err := engine.Handle(ctx, parentID, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var code string
	require.NoError(t, pool.QueryRow(ctx, "SELECT short_code FROM approvals WHERE user_id = $1", parentID).Scan(&code))
	_, err = engine.DecideApproval(ctx, childID, code, true)
	require.NoError(t, err)

	_, err = SetKillSwitch(ctx, store.NewStore(pool), parentID, true)
	require.NoError(t, err)

	reply, err := engine.Handle(ctx, parentID, "haan")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "band kar di")

	var orders int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE user_id = $1", parentID).Scan(&orders))
	require.Equal(t, 0, orders)
}
