package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hibiken/asynq"
)

// ErrEmptyMessageID means a task cannot be keyed for idempotency.
var ErrEmptyMessageID = errors.New("jobs: empty message id")

// AsynqPublisher publishes tasks to Redis through asynq.
//
// The outbox relay is the only production caller. Publishing happens after
// the outbox transaction commits, so a Redis outage cannot lose an accepted
// message: the relay retries the row until it succeeds.
type AsynqPublisher struct {
	client   *asynq.Client
	maxRetry int
	queue    string
}

// NewAsynqPublisher returns a publisher. maxRetry is the task-level retry
// budget; negative values mean no retries.
func NewAsynqPublisher(client *asynq.Client, maxRetry int) *AsynqPublisher {
	if maxRetry < 0 {
		maxRetry = 0
	}
	return &AsynqPublisher{
		client:   client,
		maxRetry: maxRetry,
		queue:    "default",
	}
}

// compile-time assertion.
var _ Publisher = (*AsynqPublisher)(nil)

// Publish implements Publisher.
func (p *AsynqPublisher) Publish(ctx context.Context, task Task) error {
	if strings.TrimSpace(task.MessageID) == "" {
		return ErrEmptyMessageID
	}

	payload, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("jobs: marshal task: %w", err)
	}

	opts := []asynq.Option{
		asynq.Queue(p.queue),
		asynq.MaxRetry(p.maxRetry),
	}
	if _, err := p.client.EnqueueContext(ctx, asynq.NewTask(string(task.Type), payload), opts...); err != nil {
		return fmt.Errorf("jobs: enqueue %s: %w", task.Type, err)
	}
	return nil
}
