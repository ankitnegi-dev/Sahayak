// Package outbox implements the transactional inbox and outbox that sit
// between Meta's webhook and the asynq queue.
//
// The webhook writes processed_messages and message_outbox in one Postgres
// transaction. Once that commits, the message is durable even if Redis is
// down, and a Meta retry is a duplicate. The relay publishes outbox rows to
// asynq and retries transient publish failures with exponential backoff.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
)

// Inbox atomically records an inbound message and its outbox row.
type Inbox struct {
	store *store.Store
}

// NewInbox returns an inbox backed by the given store.
func NewInbox(s *store.Store) *Inbox {
	return &Inbox{store: s}
}

// Accept records task exactly once. It returns false for a message ID that
// was already accepted.
//
// The processed_messages insert and the message_outbox insert share one
// transaction. If the outbox insert fails, the inbox row rolls back too, so
// the webhook can return a non-2xx and Meta's retry will be accepted.
func (i *Inbox) Accept(ctx context.Context, task jobs.Task) (bool, error) {
	if strings.TrimSpace(task.MessageID) == "" {
		return false, jobs.ErrEmptyMessageID
	}

	payload, err := json.Marshal(task)
	if err != nil {
		return false, fmt.Errorf("outbox: marshal task: %w", err)
	}

	accepted := false
	err = i.store.WithTx(ctx, func(q *store.Queries) error {
		rows, err := q.MarkMessageSeen(ctx, task.MessageID)
		if err != nil {
			return fmt.Errorf("outbox: record message: %w", err)
		}
		if rows == 0 {
			return nil
		}

		inserted, err := q.InsertOutboxTask(ctx, store.InsertOutboxTaskParams{
			DedupKey: jobs.OutboxDedupKey(task.MessageID),
			TaskType: string(task.Type),
			Payload:  payload,
		})
		if err != nil {
			return fmt.Errorf("outbox: insert task: %w", err)
		}
		if inserted == 0 {
			// The unique dedup_key caught a retry that raced the inbox insert.
			// Treat it as a duplicate rather than reporting success for a
			// second row that was never written.
			return nil
		}

		accepted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return accepted, nil
}
