package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5/pgtype"
)

// Default relay settings. They are deliberately conservative: a transient
// Redis outage produces a few retries with backoff, not a hot loop.
const (
	defaultBatchSize    = 20
	defaultLease        = 30 * time.Second
	defaultMaxAttempts  = 10
	defaultBaseBackoff  = time.Second
	defaultMaxBackoff   = 5 * time.Minute
	defaultPollInterval = time.Second
)

// DrainResult reports what one relay pass did.
type DrainResult struct {
	Claimed int
	Sent    int
	Retried int
	Dead    int
}

// Relay publishes pending outbox rows to asynq.
//
// Claiming uses FOR UPDATE SKIP LOCKED, so multiple relay processes can run
// safely. A claimed row is leased for Lease; if the relay crashes mid-publish
// another pass can take it over after the lease expires.
type Relay struct {
	Store       *store.Store
	Publisher   jobs.Publisher
	Log         *slog.Logger
	BatchSize   int
	Lease       time.Duration
	MaxAttempts int
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	Interval    time.Duration
	// Now is injectable so tests can advance the clock without sleeping.
	Now func() time.Time
}

// NewRelay returns a relay with production defaults.
func NewRelay(s *store.Store, p jobs.Publisher, log *slog.Logger) *Relay {
	return &Relay{
		Store:       s,
		Publisher:   p,
		Log:         log,
		BatchSize:   defaultBatchSize,
		Lease:       defaultLease,
		MaxAttempts: defaultMaxAttempts,
		BaseBackoff: defaultBaseBackoff,
		MaxBackoff:  defaultMaxBackoff,
		Interval:    defaultPollInterval,
		Now:         time.Now,
	}
}

// Run polls and drains the outbox until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) error {
	interval := r.Interval
	if interval <= 0 {
		interval = defaultPollInterval
	}

	// Drain once before the first tick so a restart picks up pending rows
	// immediately.
	if _, err := r.DrainOnce(ctx); err != nil {
		r.log().ErrorContext(ctx, "outbox: initial drain failed", "error", err)
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := r.DrainOnce(ctx); err != nil {
				r.log().ErrorContext(ctx, "outbox: drain failed", "error", err)
			}
		}
	}
}

// DrainOnce claims one batch and publishes each task.
//
// A publish failure is recorded on the row and is not returned as an error:
// the relay's job is to keep the outbox moving, not to crash on Redis. A
// database failure is returned so the caller can log it and retry.
func (r *Relay) DrainOnce(ctx context.Context) (DrainResult, error) {
	var result DrainResult

	if r.Store == nil {
		return result, errors.New("outbox: relay has no store")
	}
	if r.Publisher == nil {
		return result, errors.New("outbox: relay has no publisher")
	}

	now := r.now()
	batchSize := r.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	lease := r.Lease
	if lease <= 0 {
		lease = defaultLease
	}

	rows, err := r.Store.Queries().ClaimOutboxBatch(ctx, store.ClaimOutboxBatchParams{
		AvailableAt:   pgtype.Timestamptz{Time: now, Valid: true},
		Limit:         int32(batchSize),
		AvailableAt_2: pgtype.Timestamptz{Time: now.Add(lease), Valid: true},
	})
	if err != nil {
		return result, fmt.Errorf("outbox: claim batch: %w", err)
	}
	result.Claimed = len(rows)

	var errs []error
	for _, row := range rows {
		var task jobs.Task
		if err := json.Unmarshal(row.Payload, &task); err != nil {
			// A payload that cannot decode can never succeed. Dead-letter it
			// with an audit row instead of retrying forever.
			if markErr := r.markDead(ctx, row, fmt.Errorf("decode payload: %w", err)); markErr != nil {
				errs = append(errs, markErr)
			} else {
				result.Dead++
			}
			continue
		}

		if err := r.Publisher.Publish(ctx, task); err != nil {
			if int(row.Attempts) >= r.maxAttempts() {
				if markErr := r.markDead(ctx, row, err); markErr != nil {
					errs = append(errs, markErr)
				} else {
					result.Dead++
				}
				continue
			}

			delay := jobs.RetryDelay(int(row.Attempts), r.baseBackoff(), r.maxBackoff())
			if markErr := r.markRetry(ctx, row, now.Add(delay), err); markErr != nil {
				errs = append(errs, markErr)
				continue
			}
			r.log().WarnContext(ctx, "outbox: publish failed, will retry",
				"dedup_key", row.DedupKey,
				"attempts", row.Attempts,
				"retry_in", delay.String(),
			)
			result.Retried++
			continue
		}

		marked, err := r.Store.Queries().MarkOutboxSent(ctx, store.MarkOutboxSentParams{
			ID:     row.ID,
			SentAt: pgtype.Timestamptz{Time: now, Valid: true},
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("outbox: mark sent %s: %w", row.DedupKey, err))
			continue
		}
		if marked == 0 {
			// The lease expired and another relay owns this row. It will
			// finish the same work; no error is needed here.
			continue
		}
		result.Sent++
	}

	return result, errors.Join(errs...)
}

func (r *Relay) markRetry(ctx context.Context, row store.ClaimOutboxBatchRow, at time.Time, cause error) error {
	marked, err := r.Store.Queries().MarkOutboxRetry(ctx, store.MarkOutboxRetryParams{
		ID:          row.ID,
		AvailableAt: pgtype.Timestamptz{Time: at, Valid: true},
		LastError:   pgtype.Text{String: truncateError(cause), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("outbox: mark retry %s: %w", row.DedupKey, err)
	}
	if marked == 0 {
		return fmt.Errorf("outbox: retry lease lost for %s", row.DedupKey)
	}
	return nil
}

func (r *Relay) markDead(ctx context.Context, row store.ClaimOutboxBatchRow, cause error) error {
	details, err := json.Marshal(map[string]any{
		"task_type": row.TaskType,
		"attempts":  row.Attempts,
	})
	if err != nil {
		return fmt.Errorf("outbox: marshal dead-letter audit: %w", err)
	}

	err = r.Store.WithTx(ctx, func(q *store.Queries) error {
		marked, err := q.MarkOutboxDead(ctx, store.MarkOutboxDeadParams{
			ID:        row.ID,
			LastError: pgtype.Text{String: truncateError(cause), Valid: true},
		})
		if err != nil {
			return fmt.Errorf("outbox: mark dead %s: %w", row.DedupKey, err)
		}
		if marked == 0 {
			return fmt.Errorf("outbox: dead-letter lease lost for %s", row.DedupKey)
		}
		if _, err := q.AppendAudit(ctx, store.AppendAuditParams{
			Actor:      "system",
			Action:     "outbox_dead",
			EntityType: pgtype.Text{String: "outbox", Valid: true},
			EntityID:   pgtype.Text{String: row.DedupKey, Valid: true},
			Details:    details,
		}); err != nil {
			return fmt.Errorf("outbox: append dead-letter audit: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	r.log().ErrorContext(ctx, "outbox: task dead-lettered",
		"dedup_key", row.DedupKey,
		"attempts", row.Attempts,
		"error", truncateError(cause),
	)
	return nil
}

func (r *Relay) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Relay) maxAttempts() int {
	if r.MaxAttempts > 0 {
		return r.MaxAttempts
	}
	return defaultMaxAttempts
}

func (r *Relay) baseBackoff() time.Duration {
	if r.BaseBackoff > 0 {
		return r.BaseBackoff
	}
	return defaultBaseBackoff
}

func (r *Relay) maxBackoff() time.Duration {
	if r.MaxBackoff > 0 {
		return r.MaxBackoff
	}
	return defaultMaxBackoff
}

func (r *Relay) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func truncateError(err error) string {
	if err == nil {
		return ""
	}
	const maxLen = 500
	s := err.Error()
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
