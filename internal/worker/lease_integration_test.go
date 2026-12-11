//go:build integration

package worker

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/stretchr/testify/require"
)

type leaseProcessor struct {
	calls int
	reply conversation.Reply
}

func (p *leaseProcessor) Handle(context.Context, string, string) (conversation.Reply, error) {
	p.calls++
	return p.reply, nil
}

type leaseResolver struct {
	userID string
}

func (r leaseResolver) ResolveUser(context.Context, string) (string, string, error) {
	return r.userID, "parent", nil
}

type leaseSender struct {
	calls int
}

func (s *leaseSender) SendText(context.Context, string, string) error {
	s.calls++
	return nil
}

// A worker can die after claiming a job but before finishing it. The claim is
// a lease anchored at started_at: once the lease has expired, a redelivery may
// take the running row over. The take-over is the same row, so the job still
// completes exactly once.
func TestWorker_StaleRunningClaimIsRecovered(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	now := time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)

	processor := &leaseProcessor{reply: conversation.Reply{Text: "done"}}
	sender := &leaseSender{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// The first worker claims the job and then "crashes": it never calls
	// complete or retry, leaving the row in the running state.
	first := NewHandler(Options{
		Store:     store.NewStore(pool),
		Processor: processor,
		Resolver:  leaseResolver{userID: userID},
		Sender:    sender,
		Log:       logger,
		JobLease:  time.Minute,
		Now:       func() time.Time { return now },
	})
	jobKey := jobs.MessageJobKey("wamid.CRASH1")
	claimed, err := first.claim(ctx, jobKey)
	require.NoError(t, err)
	require.True(t, claimed)
	require.Zero(t, processor.calls, "a crashed worker must not have processed the job")

	// The redelivery arrives after the lease has expired. It must take over
	// the same guard row and complete the work once.
	second := NewHandler(Options{
		Store:     store.NewStore(pool),
		Processor: processor,
		Resolver:  leaseResolver{userID: userID},
		Sender:    sender,
		Log:       logger,
		JobLease:  time.Minute,
		Now:       func() time.Time { return now.Add(3 * time.Minute) },
	})
	task := jobs.Task{
		Type:       jobs.TaskHandleInboundMessage,
		MessageID:  "wamid.CRASH1",
		From:       "919812345678",
		Kind:       "text",
		Text:       "hello",
		ReceivedAt: now,
	}
	require.NoError(t, second.Process(ctx, task))
	require.Equal(t, 1, processor.calls, "the redelivery must run the processor once")
	require.Equal(t, 1, sender.calls, "the redelivery must send one reply")

	var state string
	var attempts int
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT state, attempts FROM worker_jobs WHERE job_key = $1", jobKey).Scan(&state, &attempts))
	require.Equal(t, "done", state)
	require.Equal(t, 2, attempts, "the take-over must count as a second attempt")

	// Once done, another delivery must not run the job again.
	require.NoError(t, second.Process(ctx, task))
	require.Equal(t, 1, processor.calls)
	require.Equal(t, 1, sender.calls)
}
