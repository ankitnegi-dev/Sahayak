//go:build integration

package worker_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/ankitnegi-dev/Sahayak/internal/worker"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// Shutdown must wait for an in-flight conversation to finish. Killing a worker
// halfway through a booking would leave the order and the reply inconsistent.
func TestWorkerServer_GracefulShutdownWaitsForInflightTask(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	redisOpt := testutil.Redis(t)

	started := make(chan struct{})
	release := make(chan struct{})
	processor := &fakeProcessor{fn: func(context.Context, string, string) (conversation.Reply, error) {
		close(started)
		<-release
		return conversation.Reply{Text: "booked"}, nil
	}}
	sender := &fakeSender{}
	h := newHandler(t, pool, processor, sender)

	srv := worker.NewServer(worker.ServerOptions{
		Redis:             redisOpt,
		Handler:           h,
		Concurrency:       1,
		RetryBaseDelay:    10 * time.Millisecond,
		RetryMaxDelay:     100 * time.Millisecond,
		ShutdownTimeout:   5 * time.Second,
		TaskCheckInterval: 20 * time.Millisecond,
		Log:               discardLogger(),
	})
	srv.Start()

	client := asynq.NewClient(redisOpt)
	t.Cleanup(func() { _ = client.Close() })

	task := textTask("wamid.SHUTDOWN1", "haan")
	payload, err := json.Marshal(task)
	require.NoError(t, err)
	_, err = client.Enqueue(asynq.NewTask(string(jobs.TaskHandleInboundMessage), payload), asynq.MaxRetry(0))
	require.NoError(t, err)

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start the task")
	}

	shutdownDone := make(chan struct{})
	go func() {
		srv.Shutdown()
		close(shutdownDone)
	}()

	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned before the in-flight task completed")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish after the task completed")
	}

	require.NoError(t, srv.Wait())
	require.Equal(t, 1, sender.count())
	require.Equal(t, "done", workerJobState(t, pool, jobs.MessageJobKey(task.MessageID)))
}
