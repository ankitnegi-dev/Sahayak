package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/hibiken/asynq"
)

// Default server settings. Retry timing is explicit because the defaults are
// an implementation detail of the queue library, while the backoff is part of
// our operational promise.
const (
	DefaultConcurrency       = 4
	DefaultMaxRetry          = 8
	DefaultRetryBaseDelay    = time.Second
	DefaultRetryMaxDelay     = 5 * time.Minute
	DefaultShutdownTimeout   = 20 * time.Second
	DefaultTaskCheckInterval = time.Second
)

// ServerOptions configures the asynq worker server.
type ServerOptions struct {
	Redis   asynq.RedisClientOpt
	Handler *Handler
	Log     *slog.Logger

	Concurrency       int
	RetryBaseDelay    time.Duration
	RetryMaxDelay     time.Duration
	ShutdownTimeout   time.Duration
	TaskCheckInterval time.Duration
}

// Server owns the asynq server lifecycle.
//
// Start launches processing in the background, Shutdown drains in-flight
// tasks, and Wait reports the terminal error. The split lets cmd/worker stop
// the HTTP-facing side of the system first and then wait for the conversation
// already in progress.
type Server struct {
	server  *asynq.Server
	handler *Handler
	log     *slog.Logger

	startOnce sync.Once
	doneOnce  sync.Once
	done      chan struct{}

	mu  sync.Mutex
	err error
}

// NewServer builds a worker server. It does not connect until Start or Wait.
func NewServer(opts ServerOptions) *Server {
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	base := opts.RetryBaseDelay
	if base <= 0 {
		base = DefaultRetryBaseDelay
	}
	ceiling := opts.RetryMaxDelay
	if ceiling <= 0 {
		ceiling = DefaultRetryMaxDelay
	}
	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}
	checkInterval := opts.TaskCheckInterval
	if checkInterval <= 0 {
		checkInterval = DefaultTaskCheckInterval
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	cfg := asynq.Config{
		Concurrency:       concurrency,
		ShutdownTimeout:   shutdownTimeout,
		TaskCheckInterval: checkInterval,
		Queues:            map[string]int{"default": 1},
		LogLevel:          asynq.WarnLevel,
		RetryDelayFunc: func(n int, _ error, _ *asynq.Task) time.Duration {
			return jobs.RetryDelay(n, base, ceiling)
		},
	}

	return &Server{
		server:  asynq.NewServer(opts.Redis, cfg),
		handler: opts.Handler,
		log:     log,
		done:    make(chan struct{}),
	}
}

// Start begins processing. It is safe to call once.
//
// asynq's Run helper installs its own OS signal handler and blocks until the
// process receives a signal. OpenCode's worker owns signal handling, so it
// uses Start and calls Shutdown itself; otherwise Shutdown would never unblock
// Run on Windows.
func (s *Server) Start() {
	s.startOnce.Do(func() {
		if err := s.server.Start(s.mux()); err != nil {
			s.finish(fmt.Errorf("worker: start asynq server: %w", err))
		}
	})
}

// Shutdown stops pulling tasks and waits for the in-flight ones. It blocks
// until the asynq server has fully stopped, then closes the done channel.
func (s *Server) Shutdown() {
	s.server.Shutdown()
	s.finish(nil)
}

// Wait blocks until Shutdown has finished and returns the terminal error.
func (s *Server) Wait() error {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *Server) finish(err error) {
	s.doneOnce.Do(func() {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		close(s.done)
	})
}

func (s *Server) mux() *asynq.ServeMux {
	mux := asynq.NewServeMux()

	mux.HandleFunc(string(jobs.TaskHandleInboundMessage), func(ctx context.Context, t *asynq.Task) error {
		var task jobs.Task
		if err := json.Unmarshal(t.Payload(), &task); err != nil {
			// A payload that cannot be decoded can never succeed. Log the
			// type only: the raw payload may contain the parent's text.
			s.log.ErrorContext(ctx, "worker: undecodable task discarded", "task_type", t.Type(), "error", err)
			return nil
		}
		return s.handler.Process(ctx, task)
	})

	mux.HandleFunc(string(jobs.TaskSendApology), func(ctx context.Context, t *asynq.Task) error {
		var task jobs.Task
		if err := json.Unmarshal(t.Payload(), &task); err != nil {
			s.log.ErrorContext(ctx, "worker: undecodable apology discarded", "task_type", t.Type(), "error", err)
			return nil
		}
		return s.handler.ProcessApology(ctx, task)
	})

	return mux
}
