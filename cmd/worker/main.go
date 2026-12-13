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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/ankitnegi-dev/Sahayak/internal/app"
	"github.com/ankitnegi-dev/Sahayak/internal/config"
	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/logger"
	"github.com/ankitnegi-dev/Sahayak/internal/notify"
	"github.com/ankitnegi-dev/Sahayak/internal/outbox"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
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

	sender, notifier, err := buildDelivery(cfg, st, log)
	if err != nil {
		return fmt.Errorf("configure WhatsApp delivery: %w", err)
	}

	engine := app.NewEngine(app.EngineDeps{
		Config:   cfg,
		Store:    st,
		Notifier: notifier,
	})

	handler := worker.NewHandler(worker.Options{
		Store:     st,
		Processor: engine,
		Resolver:  app.NewPhoneResolver(st),
		Sender:    sender,
		Approvals: engine,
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

// buildDelivery selects the real Cloud API sender and notifier, or the
// development log-only pair. Production never falls back silently: a missing
// credential or template is a startup error, because a logged reply is not a
// delivered reply and a fake notifier cannot obtain a child's approval.
func buildDelivery(cfg config.Config, st *store.Store, log *slog.Logger) (worker.Sender, conversation.Notifier, error) {
	if cfg.Secrets.WhatsAppAccessToken == "" || cfg.Secrets.WhatsAppPhoneID == "" {
		if cfg.IsProduction() {
			return nil, nil, errors.New(
				"production requires WHATSAPP_ACCESS_TOKEN and WHATSAPP_PHONE_NUMBER_ID; refusing to use the log sender or fake notifier")
		}
		log.Warn("WhatsApp sender not configured, replies are logged but not delivered")
		return logSender{log: log}, &conversation.FakeNotifier{}, nil
	}

	client := whatsapp.NewClient(
		cfg.Secrets.WhatsAppPhoneID,
		cfg.Secrets.WhatsAppAccessToken,
		whatsapp.WithGraphVersion(cfg.WhatsApp.GraphVersion),
		whatsapp.WithHTTPClient(&http.Client{Timeout: cfg.WhatsApp.SendTimeout}),
	)
	sender := apiSender{client: client}

	if cfg.WhatsApp.ApprovalTemplateName == "" || cfg.WhatsApp.NoticeTemplateName == "" {
		if cfg.IsProduction() {
			return nil, nil, errors.New(
				"production requires WHATSAPP_APPROVAL_TEMPLATE_NAME and WHATSAPP_NOTICE_TEMPLATE_NAME; refusing to use the fake notifier")
		}
		log.Warn("WhatsApp templates not configured, approval notifications are not delivered")
		return sender, &conversation.FakeNotifier{}, nil
	}

	n, err := notify.New(client, &notify.StoreDirectory{Store: st}, notify.Options{
		ApprovalTemplateName: cfg.WhatsApp.ApprovalTemplateName,
		NoticeTemplateName:   cfg.WhatsApp.NoticeTemplateName,
		TemplateLanguage:     cfg.WhatsApp.TemplateLanguage,
		Timeout:              cfg.WhatsApp.SendTimeout,
		Log:                  log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("configure notifier: %w", err)
	}
	return sender, n, nil
}

// apiSender delivers a direct reply through the Cloud API. Direct replies are
// always inside the customer service window because they answer a message the
// parent just sent.
type apiSender struct {
	client *whatsapp.Client
}

func (s apiSender) SendText(ctx context.Context, to, text string) error {
	return s.client.SendTextMessage(ctx, to, text)
}

// logSender is the development fallback when no WhatsApp credentials are
// configured. It records that a reply was produced without logging the text or
// the full phone number.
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
