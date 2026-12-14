// Package worker turns queued WhatsApp messages into conversation replies.
//
// The worker is idempotent at the database level. asynq may deliver a job more
// than once, but a worker_jobs row keyed by the WhatsApp message ID ensures
// only one delivery can hold the live claim. A duplicate delivery sees the
// claim or the finished state and returns without sending a second reply.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/identity"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/voice"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// DefaultJobLease is how long a running job may hold its guard before another
// worker may take it over. It must be longer than the slowest legitimate
// conversation turn (an ASR call plus an LLM call) and shorter than a parent's
// patience.
const DefaultJobLease = 2 * time.Minute

// DefaultJobTimeout bounds one conversation turn. It is deliberately shorter
// than DefaultJobLease so a slow handler is cancelled before its claim becomes
// stale and another worker can take the same job.
//
// The Phase 7a voice-note budget is: media download 20s, ffmpeg 15s, ASR 30s
// and engine 20s, for 85s total. That leaves 5s of margin under this deadline
// and 35s under the lease.
const DefaultJobTimeout = 90 * time.Second

// cleanupTimeout bounds the bookkeeping writes (retry, complete, dead-letter)
// after a cancelled job. The writes use context.WithoutCancel so an expired
// job deadline cannot also discard the retry record.
const cleanupTimeout = 5 * time.Second

// apologyText is the one message a parent receives after a permanent failure.
// It is deliberately generic: it never contains the original message, a place
// name, or any other private content.
const apologyText = "Sorry, kuch technical dikkat aa gayi. Thodi der baad phir message karein."

// pendingTurnReply is a defensive fallback for a turn row that committed with
// an empty reply. The engine always stores a reply, so this only protects
// against a future code path that forgets to.
const pendingTurnReply = "Aapki request check ho rahi hai. Hum thodi der mein update denge."

// unknownSenderReply is the only message a number with no user row receives.
// It never mentions a name, a saved place, or whether any account exists.
const unknownSenderReply = "Namaste. Yeh Sahayak ka number hai. Aapka number kisi family account se juda nahi hai. Kripya apne family member se sampark karein."

// unknownSenderWindow is how long one unknown number is suppressed after the
// one polite reply. The row is only a rate limiter and can be deleted when the
// number is seeded.
const unknownSenderWindow = 24 * time.Hour

const (
	childApprovedReply    = "Approved. The parent will confirm the ride."
	childDeniedReply      = "Denied. The parent has been told."
	childInvalidReply     = "Reply APPROVE <code> or DENY <code>. Example: APPROVE A1B2C3"
	childFailedReply      = "This approval code is not valid or has expired. Nothing was changed."
	childRateLimitedReply = "Too many incorrect approval codes. Please wait 15 minutes and try again."
	parentApprovalReply   = "Only a linked family member can approve a ride. Nothing was changed."
)

// maxApprovalFailures is the number of wrong codes one verified sender may
// submit inside approvalFailureWindow before further attempts are refused.
// The limiter keys on the verified phone, never on a user ID supplied by the
// message, and it does not reveal whether the code or the account exists.
const maxApprovalFailures = 5

// approvalFailureWindow matches the approval lifetime. A code that expires
// cannot be guessed after the parent has already been told to start again.
const approvalFailureWindow = 15 * time.Minute

const (
	voiceRepeatReply   = "Aawaz samajh nahi aayi. Kripya phir se voice note bhejein."
	voiceRejectedReply = "Voice note bahut lambi ya samajh nahi aane wali thi. Kripya chhoti voice note bhejein."
	voiceGaveUpReply   = "Hum aapki awaaz 3 baar samajh nahi paaye. Humne aapke family member ko bata diya. Koi booking nahi hui."
)

// maxVoiceAttempts is the number of unusable voice notes after which the child
// is notified instead of asking the parent to repeat again.
const maxVoiceAttempts = 3

// Processor is the conversation engine surface the handler needs.
type Processor interface {
	Handle(ctx context.Context, userID string, text string) (conversation.Reply, error)
}

// MessageProcessor is implemented by a processor that can make a turn
// idempotent by the WhatsApp message ID. The engine implements it; simple test
// doubles may keep implementing only Processor.
type MessageProcessor interface {
	HandleMessage(ctx context.Context, messageID, userID, text string) (conversation.Reply, error)
}

// Resolver maps a verified WhatsApp sender number to a user.
//
// Step 3 replaces the initial implementation with a real family lookup. The
// handler only depends on this interface so the routing policy stays out of
// the queue-processing code.
type Resolver interface {
	ResolveUser(ctx context.Context, phone string) (userID string, role string, err error)
}

// Sender posts a text reply to the parent.
//
// Step 2 replaces the temporary logging sender with the WhatsApp Cloud API.
type Sender interface {
	SendText(ctx context.Context, to string, text string) error
}

// ApprovalDecider is the conversation engine surface the worker needs for a
// child's approval reply. The child's user ID always comes from the verified
// sender phone, never from the message text.
type ApprovalDecider interface {
	DecideApprovalMessage(ctx context.Context, messageID, actorUserID, code string, approve bool) (conversation.Approval, error)
}

// VoiceProcessor turns one voice note into text. The production implementation
// downloads, converts and transcribes in memory and wipes the audio.
type VoiceProcessor interface {
	Transcribe(ctx context.Context, mediaID, mimeType string) (string, error)
}

// VoiceFailureNotifier tells the family when a parent's voice cannot be
// understood after every retry.
type VoiceFailureNotifier interface {
	NotifyVoiceUnusable(ctx context.Context, parentID string) error
}

// Options configures a Handler.
type Options struct {
	Store         *store.Store
	Processor     Processor
	Resolver      Resolver
	Sender        Sender
	Approvals     ApprovalDecider
	Voice         VoiceProcessor
	VoiceFailures VoiceFailureNotifier
	Log           *slog.Logger

	// JobLease bounds how long a running claim is trusted. Zero uses
	// DefaultJobLease.
	JobLease time.Duration

	// JobTimeout bounds one conversation turn. Zero uses DefaultJobTimeout.
	// It is always kept shorter than JobLease so a timed-out handler releases
	// its work before another worker may take over the claim.
	JobTimeout time.Duration

	// Now is injectable for tests. Nil uses time.Now.
	Now func() time.Time
}

// Handler processes inbound-message and apology jobs.
type Handler struct {
	store         *store.Store
	processor     Processor
	resolver      Resolver
	sender        Sender
	approvals     ApprovalDecider
	voice         VoiceProcessor
	voiceFailures VoiceFailureNotifier
	logger        *slog.Logger
	jobLease      time.Duration
	jobTimeout    time.Duration
	now           func() time.Time
}

// NewHandler returns a Handler. The caller is responsible for the lifetime of
// the store and the collaborators.
func NewHandler(opts Options) *Handler {
	lease := opts.JobLease
	if lease <= 0 {
		lease = DefaultJobLease
	}
	timeout := opts.JobTimeout
	if timeout <= 0 {
		timeout = DefaultJobTimeout
	}
	if timeout >= lease {
		timeout = lease / 2
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Handler{
		store:         opts.Store,
		processor:     opts.Processor,
		resolver:      opts.Resolver,
		sender:        opts.Sender,
		approvals:     opts.Approvals,
		voice:         opts.Voice,
		voiceFailures: opts.VoiceFailures,
		logger:        opts.Log,
		jobLease:      lease,
		jobTimeout:    timeout,
		now:           now,
	}
}

// Process handles one inbound WhatsApp message.
//
// A transient failure is returned to asynq so the task is retried with
// exponential backoff. A permanent failure dead-letters the job, writes one
// audit row and queues one apology through the outbox. Repeating the same
// message ID never sends a second reply or creates a second order.
func (h *Handler) Process(ctx context.Context, task jobs.Task) error {
	if err := h.validate(); err != nil {
		return err
	}
	if strings.TrimSpace(task.MessageID) == "" {
		return jobs.Permanent(errors.New("worker: task has no message id"))
	}
	// Meta's webhook sends bare digits, and a task queued before the jobs
	// boundary canonicalised them may still carry that form. Normalise here so
	// every lookup, rate-limit key and outbound send uses E.164.
	task.From = identity.CanonicalPhone(task.From)

	jobKey := jobs.MessageJobKey(task.MessageID)
	claimed, err := h.claim(ctx, jobKey)
	if err != nil {
		return err
	}
	if !claimed {
		h.logInfo(ctx, "worker: duplicate job skipped", "job_key", jobKey)
		return nil
	}

	cleanupCtx, cleanupCancel := h.cleanupContext(ctx)
	defer cleanupCancel()

	jobCtx, jobCancel := context.WithTimeout(ctx, h.jobTimeout)
	defer jobCancel()

	turn, found, err := h.lookupTurn(jobCtx, task.MessageID)
	if err != nil {
		return err
	}
	if found {
		return h.replayTurn(jobCtx, cleanupCtx, task, jobKey, turn)
	}

	userID, role, err := h.resolver.ResolveUser(jobCtx, task.From)
	if err != nil {
		if errors.Is(err, identity.ErrUnknownSender) {
			return h.handleUnknownSender(jobCtx, cleanupCtx, task, jobKey)
		}
		return h.deadLetter(cleanupCtx, task, jobKey, fmt.Errorf("resolve sender: %w", err))
	}

	if role == "child" {
		return h.handleChildMessage(jobCtx, cleanupCtx, task, jobKey, userID)
	}
	if role != "parent" {
		return h.deadLetter(cleanupCtx, task, jobKey, fmt.Errorf("worker: unsupported role %q", role))
	}

	if task.Kind == "audio" {
		return h.handleVoice(jobCtx, cleanupCtx, task, jobKey, userID)
	}
	return h.handleParentText(jobCtx, cleanupCtx, task, jobKey, userID, task.Text)
}

// handleParentText runs one parent turn, sends the reply and completes the job.
// Voice notes reach this path with the transcript as text, so there is exactly
// one place that talks to the engine and sends the answer.
func (h *Handler) handleParentText(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey, userID, text string) error {
	// Parent accounts can never decide an approval, even when they know the
	// code. Reject the command before the engine so it cannot be interpreted
	// as a new booking or a correction.
	if _, _, ok := conversation.ParseApprovalCommand(text); ok {
		return h.replyParentAndComplete(jobCtx, cleanupCtx, task, jobKey, parentApprovalReply)
	}

	reply, err := h.processMessage(jobCtx, task, userID, text)
	if err == nil && jobCtx.Err() != nil {
		err = jobCtx.Err()
	}
	if err != nil {
		if errors.Is(jobCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("worker: job exceeded %s deadline: %w", h.jobTimeout, err)
		}
		if jobs.IsPermanent(err) {
			return h.deadLetter(cleanupCtx, task, jobKey, err)
		}
		if retryErr := h.markRetry(cleanupCtx, jobKey, text, err); retryErr != nil {
			return retryErr
		}
		return fmt.Errorf("worker: handle message: %w", err)
	}

	if reply.Text != "" {
		if err := h.sender.SendText(jobCtx, task.From, reply.Text); err != nil {
			if retryErr := h.markRetry(cleanupCtx, jobKey, text, err); retryErr != nil {
				return retryErr
			}
			return fmt.Errorf("worker: send reply: %w", err)
		}
		if err := h.markTurnDelivered(cleanupCtx, task.MessageID); err != nil {
			return err
		}
	}

	if err := h.complete(cleanupCtx, jobKey); err != nil {
		return err
	}
	h.logInfo(jobCtx, "worker: message handled",
		"job_key", jobKey,
		"from", maskPhone(task.From),
	)
	return nil
}

// handleVoice transcribes a voice note and then treats its text exactly like a
// typed parent message. Audio exists only inside the pipeline; nothing in this
// function logs or stores it.
func (h *Handler) handleVoice(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey, userID string) error {
	if h.voice == nil {
		return h.deadLetter(cleanupCtx, task, jobKey, jobs.Permanent(errors.New("worker: voice pipeline is not configured")))
	}

	text, err := h.voice.Transcribe(jobCtx, task.MediaID, task.MimeType)
	if err != nil {
		switch {
		case errors.Is(err, voice.ErrUnusable):
			return h.handleUnusableVoice(jobCtx, cleanupCtx, task, jobKey, userID, err)
		case errors.Is(err, voice.ErrRejected):
			h.logInfo(jobCtx, "worker: voice note rejected", "job_key", jobKey, "from", maskPhone(task.From), "error", err)
			return h.replyParentAndComplete(jobCtx, cleanupCtx, task, jobKey, voiceRejectedReply)
		default:
			if retryErr := h.markRetry(cleanupCtx, jobKey, task.Text, err); retryErr != nil {
				return retryErr
			}
			return fmt.Errorf("worker: transcribe voice: %w", err)
		}
	}

	if err := h.resetVoiceAttempts(cleanupCtx, userID); err != nil {
		return err
	}
	task.Kind = "text"
	return h.handleParentText(jobCtx, cleanupCtx, task, jobKey, userID, text)
}

// handleUnusableVoice counts one failed attempt. The first two failures ask the
// parent to repeat; the third notifies the active child and stops asking.
func (h *Handler) handleUnusableVoice(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey, userID string, cause error) error {
	attempts, err := h.store.Queries().IncrementVoiceAttempts(jobCtx, store.IncrementVoiceAttemptsParams{
		UserID:    store.PgtypeUUID(userID),
		UpdatedAt: pgtype.Timestamptz{Time: h.now().UTC(), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("worker: count voice attempt: %w", err)
	}
	h.logInfo(jobCtx, "worker: voice note unusable", "job_key", jobKey, "from", maskPhone(task.From), "attempt", attempts, "error", cause)

	if attempts < maxVoiceAttempts {
		return h.replyParentAndComplete(jobCtx, cleanupCtx, task, jobKey, voiceRepeatReply)
	}

	if h.voiceFailures != nil {
		if notifyErr := h.voiceFailures.NotifyVoiceUnusable(jobCtx, userID); notifyErr != nil {
			h.logError(jobCtx, "worker: notify child of unusable voice", "error", notifyErr)
		}
	}
	return h.replyParentAndComplete(jobCtx, cleanupCtx, task, jobKey, voiceGaveUpReply)
}

// replyParentAndComplete sends one deterministic message and marks the job
// complete. It is used when no engine turn exists to own the reply.
func (h *Handler) replyParentAndComplete(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey, text string) error {
	if err := h.sender.SendText(jobCtx, task.From, text); err != nil {
		if retryErr := h.markRetry(cleanupCtx, jobKey, task.Text, err); retryErr != nil {
			return retryErr
		}
		return fmt.Errorf("worker: send reply: %w", err)
	}
	if err := h.complete(cleanupCtx, jobKey); err != nil {
		return err
	}
	h.logInfo(jobCtx, "worker: reply sent", "job_key", jobKey, "from", maskPhone(task.From))
	return nil
}

func (h *Handler) resetVoiceAttempts(ctx context.Context, userID string) error {
	if err := h.store.Queries().ResetVoiceAttempts(ctx, store.ResetVoiceAttemptsParams{
		UserID:    store.PgtypeUUID(userID),
		UpdatedAt: pgtype.Timestamptz{Time: h.now().UTC(), Valid: true},
	}); err != nil {
		return fmt.Errorf("worker: reset voice attempts: %w", err)
	}
	return nil
}

// ProcessApology sends the one apology queued by a dead-lettered job.
//
// The apology travels through the same outbox and the same worker guard as any
// other message, so a retry after the send cannot produce a second apology.
func (h *Handler) ProcessApology(ctx context.Context, task jobs.Task) error {
	if err := h.validate(); err != nil {
		return err
	}
	if strings.TrimSpace(task.MessageID) == "" {
		return jobs.Permanent(errors.New("worker: apology task has no message id"))
	}
	task.From = identity.CanonicalPhone(task.From)

	jobKey := jobs.ApologyJobKey(task.MessageID)
	claimed, err := h.claim(ctx, jobKey)
	if err != nil {
		return err
	}
	if !claimed {
		h.logInfo(ctx, "worker: duplicate apology skipped", "job_key", jobKey)
		return nil
	}

	cleanupCtx, cleanupCancel := h.cleanupContext(ctx)
	defer cleanupCancel()

	jobCtx, jobCancel := context.WithTimeout(ctx, h.jobTimeout)
	defer jobCancel()

	if err := h.sender.SendText(jobCtx, task.From, task.Text); err != nil {
		if retryErr := h.markRetry(cleanupCtx, jobKey, task.Text, err); retryErr != nil {
			return retryErr
		}
		return fmt.Errorf("worker: send apology: %w", err)
	}

	if err := h.complete(cleanupCtx, jobKey); err != nil {
		return err
	}
	h.logInfo(ctx, "worker: apology sent", "job_key", jobKey, "from", maskPhone(task.From))
	return nil
}

func (h *Handler) validate() error {
	switch {
	case h == nil:
		return errors.New("worker: nil handler")
	case h.store == nil:
		return errors.New("worker: handler has no store")
	case h.processor == nil:
		return errors.New("worker: handler has no processor")
	case h.resolver == nil:
		return errors.New("worker: handler has no resolver")
	case h.sender == nil:
		return errors.New("worker: handler has no sender")
	default:
		return nil
	}
}

// claim takes the database-backed idempotency guard. A duplicate delivery, a
// finished job or a live claim held by another worker returns false.
func (h *Handler) claim(ctx context.Context, jobKey string) (bool, error) {
	now := h.now().UTC()
	_, err := h.store.Queries().ClaimWorkerJob(ctx, store.ClaimWorkerJobParams{
		JobKey:      jobKey,
		StartedAt:   pgtype.Timestamptz{Time: now, Valid: true},
		StartedAt_2: pgtype.Timestamptz{Time: now.Add(-h.jobLease), Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("worker: claim job %s: %w", jobKey, err)
	}
	return true, nil
}

// cleanupContext carries the request values but not its cancellation, so the
// worker can still record a retry or completion after the job deadline fires.
func (h *Handler) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// processMessage prefers the message-aware processor so the engine can record
// its turn marker in the same transaction as the state change.
func (h *Handler) processMessage(ctx context.Context, task jobs.Task, userID, text string) (conversation.Reply, error) {
	if processor, ok := h.processor.(MessageProcessor); ok {
		return processor.HandleMessage(ctx, task.MessageID, userID, text)
	}
	return h.processor.Handle(ctx, userID, text)
}

func (h *Handler) lookupTurn(ctx context.Context, messageID string) (store.ConversationTurn, bool, error) {
	turn, err := h.store.Queries().GetConversationTurn(ctx, messageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ConversationTurn{}, false, nil
	}
	if err != nil {
		return store.ConversationTurn{}, false, fmt.Errorf("worker: load turn %s: %w", messageID, err)
	}
	return turn, true, nil
}

// replayTurn sends the reply stored by a committed engine transaction. It never
// calls the processor, so a crash after the commit cannot run the conversation
// twice or create a second order.
func (h *Handler) replayTurn(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey string, turn store.ConversationTurn) error {
	if turn.DeliveredAt.Valid {
		if err := h.complete(cleanupCtx, jobKey); err != nil {
			return err
		}
		h.logInfo(jobCtx, "worker: delivered turn replayed", "job_key", jobKey, "from", maskPhone(task.From))
		return nil
	}

	text := turn.ReplyText
	if strings.TrimSpace(text) == "" {
		text = pendingTurnReply
	}
	if err := h.sender.SendText(jobCtx, task.From, text); err != nil {
		if retryErr := h.markRetry(cleanupCtx, jobKey, task.Text, err); retryErr != nil {
			return retryErr
		}
		return fmt.Errorf("worker: send stored reply: %w", err)
	}
	if err := h.markTurnDelivered(cleanupCtx, task.MessageID); err != nil {
		return err
	}
	if err := h.complete(cleanupCtx, jobKey); err != nil {
		return err
	}
	h.logInfo(jobCtx, "worker: stored reply replayed", "job_key", jobKey, "from", maskPhone(task.From))
	return nil
}

// handleUnknownSender sends at most one polite reply per number per window and
// never calls the engine. The rate-limit claim is written before the send so
// two simultaneous unknown messages cannot both produce a reply. A failed send
// releases the claim so a retry is still able to deliver the one message.
func (h *Handler) handleUnknownSender(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey string) error {
	now := h.now().UTC()
	_, err := h.store.Queries().ClaimUnknownSenderReply(jobCtx, store.ClaimUnknownSenderReplyParams{
		Phone:           task.From,
		LastRepliedAt:   pgtype.Timestamptz{Time: now, Valid: true},
		LastRepliedAt_2: pgtype.Timestamptz{Time: now.Add(-unknownSenderWindow), Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if completeErr := h.complete(cleanupCtx, jobKey); completeErr != nil {
			return completeErr
		}
		h.logInfo(jobCtx, "worker: unknown sender reply suppressed", "job_key", jobKey, "from", maskPhone(task.From))
		return nil
	}
	if err != nil {
		return fmt.Errorf("worker: claim unknown sender reply: %w", err)
	}

	if sendErr := h.sender.SendText(jobCtx, task.From, unknownSenderReply); sendErr != nil {
		if releaseErr := h.store.Queries().ReleaseUnknownSenderReply(cleanupCtx, store.ReleaseUnknownSenderReplyParams{
			Phone:         task.From,
			LastRepliedAt: pgtype.Timestamptz{Time: now.Add(-2 * unknownSenderWindow), Valid: true},
		}); releaseErr != nil {
			h.logError(cleanupCtx, "worker: release unknown sender claim", "error", releaseErr)
		}
		if retryErr := h.markRetry(cleanupCtx, jobKey, task.Text, sendErr); retryErr != nil {
			return retryErr
		}
		return fmt.Errorf("worker: send unknown sender reply: %w", sendErr)
	}

	if err := h.complete(cleanupCtx, jobKey); err != nil {
		return err
	}
	h.logInfo(jobCtx, "worker: unknown sender replied once", "job_key", jobKey, "from", maskPhone(task.From))
	return nil
}

// handleChildMessage routes a child to the approval handler. The actor comes
// from the verified sender phone; the message only supplies the verb and code.
//
// A decision marker is written in the same transaction as the decision. On a
// redelivery the marker is read first, so a crash after the commit but before
// the reply produces the stored acknowledgement instead of a second decision.
func (h *Handler) handleChildMessage(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey, userID string) error {
	if h.approvals == nil {
		return h.deadLetter(cleanupCtx, task, jobKey, errors.New("worker: approval handler is not configured"))
	}

	turn, err := h.store.Queries().GetApprovalTurn(jobCtx, task.MessageID)
	switch {
	case err == nil:
		return h.replayApprovalTurn(jobCtx, cleanupCtx, task, jobKey, turn)
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("worker: load approval turn: %w", err)
	}

	code, approve, ok := conversation.ParseApprovalCommand(task.Text)
	if task.Kind != "text" || !ok {
		return h.replyChild(jobCtx, cleanupCtx, task, jobKey, childInvalidReply)
	}

	limited, err := h.approvalRateLimited(jobCtx, task.From)
	if err != nil {
		return err
	}
	if limited {
		h.logInfo(jobCtx, "worker: approval attempts rate limited", "job_key", jobKey, "from", maskPhone(task.From))
		return h.replyChild(jobCtx, cleanupCtx, task, jobKey, childRateLimitedReply)
	}

	approval, err := h.approvals.DecideApprovalMessage(jobCtx, task.MessageID, userID, code, approve)
	if err != nil {
		failures, recordErr := h.recordApprovalFailure(cleanupCtx, task.From)
		if recordErr != nil {
			return recordErr
		}
		h.logInfo(jobCtx, "worker: approval decision rejected",
			"job_key", jobKey,
			"from", maskPhone(task.From),
			"failures", failures,
			"error", err,
		)
		return h.replyChild(jobCtx, cleanupCtx, task, jobKey, childFailedReply)
	}

	if err := h.resetApprovalFailures(cleanupCtx, task.From); err != nil {
		return err
	}
	return h.replyChild(jobCtx, cleanupCtx, task, jobKey, approvalReply(approval.Status))
}

// approvalRateLimited reports whether this verified sender has used all of its
// attempts inside the current window. The check runs before the decision, so a
// guessed code cannot reach the approval engine while the sender is limited.
func (h *Handler) approvalRateLimited(ctx context.Context, phone string) (bool, error) {
	row, err := h.store.Queries().GetApprovalAttempts(ctx, phone)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("worker: load approval attempts: %w", err)
	}
	windowEnds := row.WindowStartedAt.Time.Add(approvalFailureWindow)
	return row.Failures >= maxApprovalFailures && h.now().UTC().Before(windowEnds), nil
}

// recordApprovalFailure increments the sender's failed-code count, starting a
// new window when the previous one has elapsed.
func (h *Handler) recordApprovalFailure(ctx context.Context, phone string) (int32, error) {
	now := h.now().UTC()
	failures, err := h.store.Queries().RecordApprovalFailure(ctx, store.RecordApprovalFailureParams{
		Phone:             phone,
		WindowStartedAt:   pgtype.Timestamptz{Time: now, Valid: true},
		WindowStartedAt_2: pgtype.Timestamptz{Time: now.Add(-approvalFailureWindow), Valid: true},
	})
	if err != nil {
		return 0, fmt.Errorf("worker: record approval failure: %w", err)
	}
	return failures, nil
}

// resetApprovalFailures clears the sender's count after a committed decision.
func (h *Handler) resetApprovalFailures(ctx context.Context, phone string) error {
	if err := h.store.Queries().ResetApprovalAttempts(ctx, store.ResetApprovalAttemptsParams{
		Phone:     phone,
		UpdatedAt: pgtype.Timestamptz{Time: h.now().UTC(), Valid: true},
	}); err != nil {
		return fmt.Errorf("worker: reset approval attempts: %w", err)
	}
	return nil
}

// replayApprovalTurn finishes a decision that already committed. It sends the
// stored outcome once and records delivery; a fully delivered marker means the
// job is already done and nothing is sent.
func (h *Handler) replayApprovalTurn(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey string, turn store.ApprovalTurn) error {
	if turn.DeliveredAt.Valid {
		return h.complete(cleanupCtx, jobKey)
	}
	// A decision committed before the original handler could clear the
	// failure count. Clear it now so the replay leaves the same state as a
	// first-time success.
	if err := h.resetApprovalFailures(cleanupCtx, task.From); err != nil {
		return err
	}
	return h.replyChild(jobCtx, cleanupCtx, task, jobKey, approvalReply(turn.Status))
}

// approvalReply maps a stored decision status onto the child's acknowledgement.
func approvalReply(status string) string {
	if status == "approved" {
		return childApprovedReply
	}
	return childDeniedReply
}

// replyChild sends one deterministic acknowledgement and completes the job. A
// send failure is retried; the approval decision itself is already committed
// and is never undone by a message failure. Marking the approval turn delivered
// is a no-op for replies that did not create a decision.
func (h *Handler) replyChild(jobCtx, cleanupCtx context.Context, task jobs.Task, jobKey, text string) error {
	if err := h.sender.SendText(jobCtx, task.From, text); err != nil {
		if retryErr := h.markRetry(cleanupCtx, jobKey, task.Text, err); retryErr != nil {
			return retryErr
		}
		return fmt.Errorf("worker: send child reply: %w", err)
	}
	if _, err := h.store.Queries().MarkApprovalTurnDelivered(cleanupCtx, store.MarkApprovalTurnDeliveredParams{
		MessageID:   task.MessageID,
		DeliveredAt: pgtype.Timestamptz{Time: h.now().UTC(), Valid: true},
	}); err != nil {
		return fmt.Errorf("worker: mark approval turn delivered: %w", err)
	}
	if err := h.complete(cleanupCtx, jobKey); err != nil {
		return err
	}
	h.logInfo(jobCtx, "worker: child message handled", "job_key", jobKey, "from", maskPhone(task.From))
	return nil
}

func (h *Handler) markTurnDelivered(ctx context.Context, messageID string) error {
	if strings.TrimSpace(messageID) == "" {
		return nil
	}
	_, err := h.store.Queries().MarkConversationTurnDelivered(ctx, store.MarkConversationTurnDeliveredParams{
		MessageID:   messageID,
		DeliveredAt: pgtype.Timestamptz{Time: h.now().UTC(), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("worker: mark turn delivered %s: %w", messageID, err)
	}
	return nil
}

func (h *Handler) markRetry(ctx context.Context, jobKey, messageText string, cause error) error {
	_, err := h.store.Queries().RetryWorkerJob(ctx, store.RetryWorkerJobParams{
		JobKey:    jobKey,
		LastError: pgtype.Text{String: jobs.SanitizeError(cause, messageText), Valid: true},
		UpdatedAt: pgtype.Timestamptz{Time: h.now().UTC(), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("worker: mark retry %s: %w", jobKey, err)
	}
	return nil
}

func (h *Handler) complete(ctx context.Context, jobKey string) error {
	_, err := h.store.Queries().CompleteWorkerJob(ctx, store.CompleteWorkerJobParams{
		JobKey:     jobKey,
		FinishedAt: pgtype.Timestamptz{Time: h.now().UTC(), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("worker: complete job %s: %w", jobKey, err)
	}
	return nil
}

// deadLetter records the failure and queues exactly one apology. All three
// writes share a transaction: either the job is failed, audited and apologised
// for together, or the job stays running and asynq retries it.
func (h *Handler) deadLetter(ctx context.Context, task jobs.Task, jobKey string, cause error) error {
	now := h.now().UTC()
	safeCause := jobs.SanitizeError(cause, task.Text)
	details, err := json.Marshal(map[string]any{
		"task_type": string(task.Type),
		"kind":      task.Kind,
		"attempts":  1,
	})
	if err != nil {
		return fmt.Errorf("worker: marshal dead-letter audit: %w", err)
	}

	apologyPayload, err := json.Marshal(jobs.Task{
		Type:       jobs.TaskSendApology,
		MessageID:  task.MessageID,
		From:       task.From,
		Kind:       task.Kind,
		Text:       apologyText,
		ReceivedAt: now,
	})
	if err != nil {
		return fmt.Errorf("worker: marshal apology: %w", err)
	}

	err = h.store.WithTx(ctx, func(q *store.Queries) error {
		if _, err := q.FailWorkerJob(ctx, store.FailWorkerJobParams{
			JobKey:     jobKey,
			FinishedAt: pgtype.Timestamptz{Time: now, Valid: true},
			LastError:  pgtype.Text{String: safeCause, Valid: true},
		}); err != nil {
			return fmt.Errorf("worker: fail job %s: %w", jobKey, err)
		}

		if _, err := q.AppendAudit(ctx, store.AppendAuditParams{
			Actor:      "system",
			Action:     "job_dead_letter",
			EntityType: pgtype.Text{String: "job", Valid: true},
			EntityID:   pgtype.Text{String: jobKey, Valid: true},
			Details:    details,
		}); err != nil {
			return fmt.Errorf("worker: append dead-letter audit: %w", err)
		}

		// ON CONFLICT DO NOTHING makes the apology idempotent even if a
		// retry reaches this transaction twice.
		if _, err := q.InsertOutboxTask(ctx, store.InsertOutboxTaskParams{
			DedupKey: jobs.ApologyJobKey(task.MessageID),
			TaskType: string(jobs.TaskSendApology),
			Payload:  apologyPayload,
		}); err != nil {
			return fmt.Errorf("worker: queue apology: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	h.logError(ctx, "worker: job dead-lettered",
		"job_key", jobKey,
		"from", maskPhone(task.From),
		"error", safeCause,
	)
	return nil
}

func (h *Handler) loggerOr() *slog.Logger {
	if h.logger != nil {
		return h.logger
	}
	return slog.Default()
}

func (h *Handler) logInfo(ctx context.Context, msg string, args ...any) {
	h.loggerOr().InfoContext(ctx, msg, args...)
}

func (h *Handler) logError(ctx context.Context, msg string, args ...any) {
	h.loggerOr().ErrorContext(ctx, msg, args...)
}

// maskPhone hides the middle of a number so logs stay DPDP-friendly.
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
