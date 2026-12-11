//go:build integration

package conversation

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/stretchr/testify/require"
)

type unreachableNotifier struct {
	calls int
}

func (n *unreachableNotifier) Notify(context.Context, string, string) error {
	n.calls++
	return fmt.Errorf("%w: text and template both failed", ErrRecipientUnreachable)
}

func (n *unreachableNotifier) NotifyApproval(context.Context, string, string, string) error {
	n.calls++
	return fmt.Errorf("%w: text and template both failed", ErrRecipientUnreachable)
}

// When the child cannot be reached, the parent must be told and the pending
// approval must be voided. Leaving the parent in awaiting_approval would make
// them wait 15 minutes for a decision that can never arrive.
func TestApproval_UnreachableChildReturnsParentToIdle(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	parentID := testutil.CreateUser(t, pool, "+919811110001", "parent")
	childID := testutil.CreateUser(t, pool, "+919811110002", "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', 'Home')", parentID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')", childID, parentID)
	require.NoError(t, err)

	notifier := &unreachableNotifier{}
	clock := &fakeClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}
	checker := safety.NewChecker(store.NewStore(pool), clock, safety.DefaultConfig())
	engine := NewEngine(store.NewStore(pool), llm.FakeExtractor{}, &FakeBooker{}, checker, notifier, clock)

	reply, err := engine.Handle(ctx, parentID, "ghar se IGI Airport Terminal 3")
	require.NoError(t, err)
	require.Contains(t, reply.Text, "family")
	require.Equal(t, 1, notifier.calls)

	var state string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT state FROM conversations WHERE user_id = $1", parentID).Scan(&state))
	require.Equal(t, "idle", state)

	var status string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT status FROM approvals WHERE user_id = $1", parentID).Scan(&status))
	require.Equal(t, "void", status)
}
