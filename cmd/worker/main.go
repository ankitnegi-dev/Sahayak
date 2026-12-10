// Command worker runs background jobs: transcribing voice notes, driving the
// conversation state machine, creating bookings and polling ride status.
//
// It is a separate process from the API so that a slow ASR call or a wedged
// provider cannot block webhook acknowledgements. The API only writes the
// transactional inbox and outbox; this process runs the outbox relay beside
// the asynq server.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/ankitnegi-dev/Sahayak/internal/app"
	"github.com/ankitnegi-dev/Sahayak/internal/config"
	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/logger"
	"github.com/ankitnegi-dev/Sahayak/internal/outbox"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/worker"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	log := logger.New(logger.Options{
		Environment: cfg.Env,
		Level:       os.Getenv("LOG_LEVEL"),
	})
	slog.SetDefault(log)

	log.Info("worker starting", "env", cfg.Env, "version", version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, cfg.DB.URL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	redisOpt := asynq.RedisClientOpt{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	}

	client := asynq.NewClient(redisOpt)
	defer func() {
		if err := client.Close(); err != nil {
			log.Error("close asynq client", "error", err)
		}
	}()

	st := store.NewStore(pool)
	publisher := jobs.NewAsynqPublisher(client, worker.DefaultMaxRetry)
	relay := outbox.NewRelay(st, publisher, log)

	engine := app.NewEngine(app.EngineDeps{
		Config:   cfg,
		Store:    st,
		Notifier: &conversation.FakeNotifier{},
	})

	handler := worker.NewHandler(worker.Options{
		Store:     st,
		Processor: engine,
		Resolver:  app.NewPhoneResolver(st),
		Sender:    logSender{log: log},
		Log:       log,
	})

	srv := worker.NewServer(worker.ServerOptions{
		Redis:   redisOpt,
		Handler: handler,
		Log:     log,
	})

	relayCtx, cancelRelay := context.WithCancel(ctx)
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		if err := relay.Run(relayCtx); err != nil {
			log.Error("outbox relay stopped", "error", err)
		}
	}()

	srv.Start()
	log.Info("worker ready",
		"handlers", []string{string(jobs.TaskHandleInboundMessage), string(jobs.TaskSendApology)},
		"queue", "default",
	)

	<-ctx.Done()
	log.Info("shutdown signal received, draining")

	cancelRelay()
	<-relayDone

	// Shutdown waits for an in-flight conversation to finish. Killing it
	// halfway through a booking would leave the order and the reply
	// inconsistent.
	srv.Shutdown()
	if err := srv.Wait(); err != nil {
		return fmt.Errorf("worker server: %w", err)
	}

	log.Info("worker stopped cleanly")
	return nil
}

// logSender is the Phase 7a step 1 placeholder. Step 2 replaces it with the
// WhatsApp Cloud API sender. Until then it records that a reply was produced
// without logging the text or the full phone number.
type logSender struct {
	log *slog.Logger
}

func (s logSender) SendText(_ context.Context, to string, text string) error {
	s.log.Warn("worker: reply not sent, WhatsApp sender not configured",
		"to", maskPhone(to),
		"chars", len(text),
	)
	return nil
}

func maskPhone(phone string) string {
	if phone == "" {
		return ""
	}
	runes := []rune(phone)
	if len(runes) < 4 {
		return "****"
	}
	return string(runes[:2]) + strings.Repeat("*", len(runes)-4) + string(runes[len(runes)-2:])
}

var version = "dev"
