//go:build integration

package conversation

import (
	"context"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/stretchr/testify/require"
)

func TestCorrection_BarePlaceAfterApprovalSetsDropAndConfirms(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := testUser(t, pool, "+91980000001", map[string]string{"ghar": "Home", "mandir": "Temple"})
	childID := testUser(t, pool, "+91980000002", map[string]string{})
	_, err := pool.Exec(ctx, "INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')", childID, parentID)
	require.NoError(t, err)

	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	checker := safety.NewChecker(store.NewStore(pool), clock, safety.DefaultConfig())
	notifier := &FakeNotifier{}
	engine := NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &FakeBooker{}, checker, notifier, clock)

	_, err = engine.Handle(ctx, parentID, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var code string
	require.NoError(t, pool.QueryRow(ctx, "SELECT short_code FROM approvals WHERE user_id = $1", parentID).Scan(&code))
	_, err = engine.DecideApproval(ctx, childID, code, true)
	require.NoError(t, err)

	reply, err := engine.Handle(ctx, parentID, "mandir")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "Updated drop.")
	require.Contains(t, reply.Text, "Pickup: Home")
	require.Contains(t, reply.Text, "Drop: Temple")
	require.Contains(t, reply.Text, "Kya yeh sahi hai?")

	var status string
	require.NoError(t, pool.QueryRow(ctx, "SELECT status FROM approvals WHERE short_code = $1", code).Scan(&status))
	require.Equal(t, "void", status)

	var state string
	var raw []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT state, context FROM conversations WHERE user_id = $1", parentID).Scan(&state, &raw))
	require.Equal(t, "awaiting_confirmation", state)
	cc, err := UnmarshalContext(raw)
	require.NoError(t, err)
	require.Equal(t, "Home", cc.Pickup)
	require.Equal(t, "Temple", cc.Drop)

	var approvals int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM approvals WHERE user_id = $1", parentID).Scan(&approvals))
	require.Equal(t, 1, approvals, "a saved destination must not create a new approval")
}

func TestCorrection_NewUnsavedDestinationCreatesNewApproval(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := testUser(t, pool, "+91980000001", map[string]string{"ghar": "Home"})
	childID := testUser(t, pool, "+91980000002", map[string]string{})
	_, err := pool.Exec(ctx, "INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')", childID, parentID)
	require.NoError(t, err)

	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	checker := safety.NewChecker(store.NewStore(pool), clock, safety.DefaultConfig())
	notifier := &FakeNotifier{}
	engine := NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &FakeBooker{}, checker, notifier, clock)

	_, err = engine.Handle(ctx, parentID, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var oldCode string
	require.NoError(t, pool.QueryRow(ctx, "SELECT short_code FROM approvals WHERE user_id = $1", parentID).Scan(&oldCode))
	_, err = engine.DecideApproval(ctx, childID, oldCode, true)
	require.NoError(t, err)

	reply, err := engine.Handle(ctx, parentID, "5 MG Road")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "Updated drop.")
	require.Contains(t, reply.Text, "pooch raha hoon")

	var oldStatus string
	require.NoError(t, pool.QueryRow(ctx, "SELECT status FROM approvals WHERE short_code = $1", oldCode).Scan(&oldStatus))
	require.Equal(t, "void", oldStatus)

	var approvals int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM approvals WHERE user_id = $1", parentID).Scan(&approvals))
	require.Equal(t, 2, approvals)

	var newCode, newStatus string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT short_code, status FROM approvals WHERE user_id = $1 AND status = 'pending'", parentID).Scan(&newCode, &newStatus))
	require.Equal(t, "pending", newStatus)
	require.NotEqual(t, oldCode, newCode)

	var state string
	var raw []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT state, context FROM conversations WHERE user_id = $1", parentID).Scan(&state, &raw))
	require.Equal(t, "awaiting_approval", state)
	cc, err := UnmarshalContext(raw)
	require.NoError(t, err)
	require.Equal(t, "Home", cc.Pickup)
	require.Equal(t, "5 MG Road", cc.Drop)

	childNotified := false
	for _, m := range notifier.Messages {
		if m.To == childID && m.Text != "" {
			childNotified = true
		}
	}
	require.True(t, childNotified, "child must be notified about the new approval")

	_, err = engine.DecideApproval(ctx, childID, oldCode, true)
	require.Error(t, err, "old code must be rejected")
}

func TestCorrection_HaanAfterUnsavedCorrectionDoesNotBook(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := testUser(t, pool, "+91980000001", map[string]string{"ghar": "Home"})
	childID := testUser(t, pool, "+91980000002", map[string]string{})
	_, err := pool.Exec(ctx, "INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')", childID, parentID)
	require.NoError(t, err)

	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	checker := safety.NewChecker(store.NewStore(pool), clock, safety.DefaultConfig())
	engine := NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &FakeBooker{}, checker, &FakeNotifier{}, clock)

	_, err = engine.Handle(ctx, parentID, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var code string
	require.NoError(t, pool.QueryRow(ctx, "SELECT short_code FROM approvals WHERE user_id = $1", parentID).Scan(&code))
	_, err = engine.DecideApproval(ctx, childID, code, true)
	require.NoError(t, err)

	_, err = engine.Handle(ctx, parentID, "5 MG Road")
	require.NoError(t, err)

	reply, err := engine.Handle(ctx, parentID, "haan")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "pooch raha hoon")

	var orders, orderAudits int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE user_id = $1", parentID).Scan(&orders))
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM audit_log WHERE action = 'order_created' AND actor = $1", parentID).Scan(&orderAudits))
	require.Equal(t, 0, orders, "must not book after a correction to an unsaved destination")
	require.Equal(t, 0, orderAudits, "must not create an order_created audit row")
}

func TestCorrection_MandirSeSetsPickup(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := testUser(t, pool, "+91980000001", map[string]string{"ghar": "Home", "mandir": "Temple"})
	childID := testUser(t, pool, "+91980000002", map[string]string{})
	_, err := pool.Exec(ctx, "INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')", childID, parentID)
	require.NoError(t, err)

	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	checker := safety.NewChecker(store.NewStore(pool), clock, safety.DefaultConfig())
	engine := NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &FakeBooker{}, checker, &FakeNotifier{}, clock)

	_, err = engine.Handle(ctx, parentID, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var code string
	require.NoError(t, pool.QueryRow(ctx, "SELECT short_code FROM approvals WHERE user_id = $1", parentID).Scan(&code))
	_, err = engine.DecideApproval(ctx, childID, code, true)
	require.NoError(t, err)

	reply, err := engine.Handle(ctx, parentID, "mandir se")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "Updated pickup.")
	require.Contains(t, reply.Text, "pooch raha hoon")

	var status string
	require.NoError(t, pool.QueryRow(ctx, "SELECT status FROM approvals WHERE short_code = $1", code).Scan(&status))
	require.Equal(t, "void", status)

	var state string
	var raw []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT state, context FROM conversations WHERE user_id = $1", parentID).Scan(&state, &raw))
	require.Equal(t, "awaiting_approval", state)
	cc, err := UnmarshalContext(raw)
	require.NoError(t, err)
	require.Equal(t, "Temple", cc.Pickup)
	require.Equal(t, "IGI Airport Terminal 3", cc.Drop)

	var pending int
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM approvals WHERE user_id = $1 AND status = 'pending'", parentID).Scan(&pending))
	require.Equal(t, 1, pending, "unsaved drop must get a fresh approval")
}

func TestCorrection_BarePlaceWhileAwaitingApprovalSetsDrop(t *testing.T) {
	pool := testPool(t)
	cleanDB(t, pool)
	ctx := context.Background()

	parentID := testUser(t, pool, "+91980000001", map[string]string{"ghar": "Home", "mandir": "Temple"})
	childID := testUser(t, pool, "+91980000002", map[string]string{})
	_, err := pool.Exec(ctx, "INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')", childID, parentID)
	require.NoError(t, err)

	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	checker := safety.NewChecker(store.NewStore(pool), clock, safety.DefaultConfig())
	engine := NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &FakeBooker{}, checker, &FakeNotifier{}, clock)

	_, err = engine.Handle(ctx, parentID, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)

	var code string
	require.NoError(t, pool.QueryRow(ctx, "SELECT short_code FROM approvals WHERE user_id = $1", parentID).Scan(&code))

	reply, err := engine.Handle(ctx, parentID, "mandir")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "Updated drop.")
	require.Contains(t, reply.Text, "Kya yeh sahi hai?")

	var status string
	require.NoError(t, pool.QueryRow(ctx, "SELECT status FROM approvals WHERE short_code = $1", code).Scan(&status))
	require.Equal(t, "void", status)

	var state string
	var raw []byte
	require.NoError(t, pool.QueryRow(ctx, "SELECT state, context FROM conversations WHERE user_id = $1", parentID).Scan(&state, &raw))
	require.Equal(t, "awaiting_confirmation", state)
	cc, err := UnmarshalContext(raw)
	require.NoError(t, err)
	require.Equal(t, "Home", cc.Pickup)
	require.Equal(t, "Temple", cc.Drop)
}
