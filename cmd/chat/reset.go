package main

import (
	"context"
	"fmt"

	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// resetConversation resets the test parent's conversation to idle and voids
// any open approvals. It never deletes orders, audit rows or other user data.
func resetConversation(ctx context.Context, pool *pgxpool.Pool, parentID string) error {
	s := store.NewStore(pool)
	return s.WithTx(ctx, func(q *store.Queries) error {
		if _, err := q.UpsertConversation(ctx, store.UpsertConversationParams{
			UserID:  store.PgtypeUUID(parentID),
			State:   "idle",
			Context: []byte("{}"),
		}); err != nil {
			return fmt.Errorf("reset conversation: %w", err)
		}

		approvals, err := q.ListOpenApprovalsForUser(ctx, store.PgtypeUUID(parentID))
		if err != nil {
			return fmt.Errorf("list open approvals: %w", err)
		}
		for _, approval := range approvals {
			rows, err := q.VoidApproval(ctx, approval.ID)
			if err != nil {
				return fmt.Errorf("void approval %s: %w", approval.ShortCode, err)
			}
			if rows == 0 {
				return fmt.Errorf("void approval %s: no open approval", approval.ShortCode)
			}
		}
		return nil
	})
}
