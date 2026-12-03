//go:build integration

package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReset_PreservesOrderAndAuditRows(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := createParent(t, pool, "+91980000001", map[string]string{
		"ghar": "Home", "mandir": "Temple",
	})
	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	engine := testEngine(t, pool, clock)

	reply, err := engine.Handle(ctx, parentID, "ghar se mandir")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "Kya yeh sahi hai?")
	reply, err = engine.Handle(ctx, parentID, "haan")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "book ho gaya")

	var ordersBefore, auditsBefore int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE user_id = $1", parentID).Scan(&ordersBefore))
	require.Equal(t, 1, ordersBefore)
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM audit_log WHERE action = 'order_created' AND actor = $1", parentID).Scan(&auditsBefore))
	require.GreaterOrEqual(t, auditsBefore, 1)

	require.NoError(t, resetConversation(ctx, pool, parentID))

	var ordersAfter, auditsAfter int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE user_id = $1", parentID).Scan(&ordersAfter))
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM audit_log WHERE action = 'order_created' AND actor = $1", parentID).Scan(&auditsAfter))
	require.Equal(t, ordersBefore, ordersAfter, "reset must not delete orders")
	require.Equal(t, auditsBefore, auditsAfter, "reset must not delete audit rows")

	var state, contextText string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT state, context::text FROM conversations WHERE user_id = $1", parentID).Scan(&state, &contextText))
	require.Equal(t, "idle", state)
	require.JSONEq(t, "{}", contextText)
}

func TestReset_VoidsPendingAndApprovedApprovals(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()
	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	engine := testEngine(t, pool, clock)

	// Pending approval.
	pendingParent := createParent(t, pool, "+91980000001", map[string]string{"ghar": "Home"})
	createChildLink(t, pool, pendingParent, "+91980000002")
	_, err := engine.Handle(ctx, pendingParent, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var pendingCode string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT short_code FROM approvals WHERE user_id = $1", pendingParent).Scan(&pendingCode))

	require.NoError(t, resetConversation(ctx, pool, pendingParent))

	var pendingCount int
	var pendingStatus string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*), max(status) FROM approvals WHERE user_id = $1", pendingParent).Scan(&pendingCount, &pendingStatus))
	require.Equal(t, 1, pendingCount, "reset must not delete approvals")
	require.Equal(t, "void", pendingStatus)

	// Approved approval.
	approvedParent := createParent(t, pool, "+91980000003", map[string]string{"ghar": "Home"})
	approvedChild := createChildLink(t, pool, approvedParent, "+91980000004")
	_, err = engine.Handle(ctx, approvedParent, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var approvedCode string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT short_code FROM approvals WHERE user_id = $1", approvedParent).Scan(&approvedCode))
	_, err = engine.DecideApproval(ctx, approvedChild, approvedCode, true)
	require.NoError(t, err)

	require.NoError(t, resetConversation(ctx, pool, approvedParent))

	var approvedCount int
	var approvedStatus string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*), max(status) FROM approvals WHERE user_id = $1", approvedParent).Scan(&approvedCount, &approvedStatus))
	require.Equal(t, 1, approvedCount, "reset must not delete approvals")
	require.Equal(t, "void", approvedStatus)
}

func TestReset_PreservesUsersPlacesLimitsFamilyLinks(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := createParent(t, pool, "+91980000001", map[string]string{
		"ghar": "Home", "mandir": "Temple",
	})
	childID := createChildLink(t, pool, parentID, "+91980000002")
	_, err := pool.Exec(ctx,
		"INSERT INTO limits (user_id, per_ride_cap_paise, daily_cap_paise, allowed_hours_start, allowed_hours_end, kill_switch) VALUES ($1, 12345, 67890, 7, 21, false)",
		parentID)
	require.NoError(t, err)

	counts := func() (users, places, limits, links int) {
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&users))
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM saved_places").Scan(&places))
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM limits").Scan(&limits))
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM family_links").Scan(&links))
		return
	}
	usersBefore, placesBefore, limitsBefore, linksBefore := counts()

	require.NoError(t, resetConversation(ctx, pool, parentID))

	usersAfter, placesAfter, limitsAfter, linksAfter := counts()
	require.Equal(t, usersBefore, usersAfter, "users must be unchanged")
	require.Equal(t, placesBefore, placesAfter, "saved places must be unchanged")
	require.Equal(t, limitsBefore, limitsAfter, "limits must be unchanged")
	require.Equal(t, linksBefore, linksAfter, "family links must be unchanged")

	var perRide, daily int64
	var start, end int16
	var killSwitch bool
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT per_ride_cap_paise, daily_cap_paise, allowed_hours_start, allowed_hours_end, kill_switch FROM limits WHERE user_id = $1",
		parentID).Scan(&perRide, &daily, &start, &end, &killSwitch))
	require.EqualValues(t, 12345, perRide)
	require.EqualValues(t, 67890, daily)
	require.EqualValues(t, 7, start)
	require.EqualValues(t, 21, end)
	require.False(t, killSwitch)

	var linkedChild string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT child_id::text FROM family_links WHERE parent_id = $1", parentID).Scan(&linkedChild))
	require.Equal(t, childID, linkedChild)
}
