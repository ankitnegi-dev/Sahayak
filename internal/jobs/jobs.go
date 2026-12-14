// Package jobs defines the contract between the API and the worker.
//
// The API never processes a message inline. It verifies the webhook, writes
// the message ID and its outbox row in one transaction, and returns 200. The
// worker picks the job up and does the slow work: downloading audio,
// transcribing, running the conversation engine and creating bookings.
//
// This split is what stops a slow ASR provider from causing Meta to time out
// and retry the webhook. See ADR-002 and ADR-047.
package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/identity"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
)

// TaskType names the kinds of work the worker handles.
type TaskType string

const (
	// TaskHandleInboundMessage is the Phase 2 task: transcribe, converse,
	// and reply.
	TaskHandleInboundMessage TaskType = "whatsapp:inbound_message"

	// TaskSendApology is the one message sent after a permanent job failure.
	// It travels through the outbox so a retry cannot send a second apology.
	TaskSendApology TaskType = "whatsapp:send_apology"
)

// Task is one unit of work handed from the API to the worker.
//
// The payload is deliberately small and self-contained. Audio is NOT carried
// here: the worker fetches it using the access token, because storing voice
// data in the queue would undermine the promise that audio is deleted right
// after processing.
type Task struct {
	Type TaskType `json:"type"`

	// MessageID is the WhatsApp message ID, carried through so the worker can
	// write it to the audit log and reconcile retries.
	MessageID string `json:"message_id"`

	// From is the sender's WhatsApp ID in E.164 form, with the leading plus.
	// Meta's webhook sends bare digits; FromWhatsApp canonicalises them so
	// identity lookup and outbound sends both use one representation.
	From string `json:"from"`

	// ProfileName is the parent's display name if Meta sent one.
	ProfileName string `json:"profile_name,omitempty"`

	// Kind is the message type: text, audio, and so on.
	Kind string `json:"kind"`

	// Text is the body for text messages.
	Text string `json:"text,omitempty"`

	// MediaID is the Meta media ID for attachments. The worker resolves it
	// into a temporary URL at processing time.
	MediaID string `json:"media_id,omitempty"`

	// MimeType is the media MIME type, such as "audio/ogg; codecs=opus".
	MimeType string `json:"mime_type,omitempty"`

	// Filename is the original filename for documents.
	Filename string `json:"filename,omitempty"`

	// IsForwarded marks forwarded content, which the safety layer treats as
	// untrusted third-party input.
	IsForwarded bool `json:"is_forwarded"`

	// ReceivedAt is when the API accepted the message, used for timeout and
	// staleness decisions in the conversation engine.
	ReceivedAt time.Time `json:"received_at"`
}

// FromWhatsApp converts a normalised WhatsApp message into a Task.
//
// The conversion lives here rather than in the webhook handler so that the
// API does not need to know the queue's payload shape, and so that a new
// message type needs a change in exactly one place.
func FromWhatsApp(msg whatsapp.IncomingMessage) Task {
	return Task{
		Type:        TaskHandleInboundMessage,
		MessageID:   msg.ID,
		From:        identity.CanonicalPhone(msg.From),
		ProfileName: msg.ProfileName,
		Kind:        msg.Type,
		Text:        msg.Text,
		MediaID:     msg.MediaID,
		MimeType:    msg.MimeType,
		Filename:    msg.Filename,
		IsForwarded: msg.IsForwarded,
		ReceivedAt:  msg.Timestamp,
	}
}

// Publisher enqueues a task for the worker. It is implemented by the asynq
// adapter in production and by recording fakes in tests.
type Publisher interface {
	Publish(ctx context.Context, task Task) error
}

// MessageJobKey is the worker guard key for an inbound WhatsApp message.
// It is deliberately derived from the message ID, not from a phone number or
// a generated request ID, so every delivery of the same message maps to the
// same guard row.
func MessageJobKey(messageID string) string {
	return "message:" + messageID
}

// ApologyJobKey is the worker guard key for the one apology sent after a
// permanent inbound-message failure.
func ApologyJobKey(messageID string) string {
	return "apology:" + messageID
}

// OutboxDedupKey is the unique key for the inbound task in message_outbox.
func OutboxDedupKey(messageID string) string {
	return "msg:" + messageID
}

// permanentError marks an error that retrying cannot fix. The worker
// dead-letters these immediately instead of burning the retry budget.
type permanentError struct {
	err error
}

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent wraps err so the worker dead-letters it without retrying.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	if IsPermanent(err) {
		return err
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err was wrapped with Permanent.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	var pe *permanentError
	return errors.As(err, &pe)
}

// RetryDelay returns an exponential backoff delay for the given attempt,
// capped at max. This is supplied to asynq so retry timing is explicit and
// testable instead of depending on a library default.
func RetryDelay(attempt int, base, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if base <= 0 {
		return 0
	}
	if max <= 0 {
		max = base
	}

	d := base
	for i := 1; i < attempt; i++ {
		if d >= max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}
