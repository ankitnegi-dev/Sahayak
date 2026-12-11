// Package notify implements business-initiated WhatsApp notifications.
//
// A free-form text can only be delivered inside the 24-hour customer service
// window. When Meta rejects it with error 131047, the notifier sends the
// configured, pre-approved template instead. If that also fails, the caller
// receives conversation.ErrRecipientUnreachable and can stop waiting for a
// reply that will never arrive.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Sender is the Cloud API surface the notifier needs.
type Sender interface {
	SendTextMessage(ctx context.Context, to, body string) error
	SendTemplateMessage(ctx context.Context, to, name, language string, bodyParams []string) error
}

// Directory resolves a user ID to a phone number and records audit rows.
//
// It is an interface so the notifier can be tested without a database and so
// the audit sink can be replaced independently of the identity lookup.
type Directory interface {
	Phone(ctx context.Context, userID string) (string, error)
	AppendAudit(ctx context.Context, action, userID string, details []byte) error
}

// Options configures a Notifier.
type Options struct {
	TemplateName     string
	TemplateLanguage string
	Timeout          time.Duration
	Log              *slog.Logger
}

// Notifier sends the messages the conversation engine produces for users.
type Notifier struct {
	sender   Sender
	dir      Directory
	template string
	language string
	timeout  time.Duration
	log      *slog.Logger
}

// DefaultTimeout bounds one notification attempt, including the template
// fallback. Both attempts share the same deadline so a slow Graph API cannot
// hold a conversation turn open indefinitely.
const DefaultTimeout = 10 * time.Second

// New returns a Notifier. Missing template configuration is rejected here,
// before the process starts serving traffic.
func New(sender Sender, dir Directory, opts Options) (*Notifier, error) {
	if sender == nil {
		return nil, errors.New("notify: sender is required")
	}
	if dir == nil {
		return nil, errors.New("notify: directory is required")
	}
	if strings.TrimSpace(opts.TemplateName) == "" {
		return nil, errors.New("notify: template name is required")
	}
	if strings.TrimSpace(opts.TemplateLanguage) == "" {
		return nil, errors.New("notify: template language is required")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	return &Notifier{
		sender:   sender,
		dir:      dir,
		template: opts.TemplateName,
		language: opts.TemplateLanguage,
		timeout:  timeout,
		log:      log,
	}, nil
}

// Notify sends text to a user, falling back to the approved template when the
// customer service window is closed.
func (n *Notifier) Notify(ctx context.Context, userID, text string) error {
	if strings.TrimSpace(userID) == "" {
		return errors.New("notify: user id is required")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("notify: message text is required")
	}

	phone, err := n.dir.Phone(ctx, userID)
	if err != nil {
		return fmt.Errorf("notify: resolve recipient: %w", err)
	}

	attemptCtx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	if err := n.sender.SendTextMessage(attemptCtx, phone, text); err == nil {
		return nil
	} else if !whatsapp.IsWindowClosed(err) {
		// Throttling, malformed responses and timeouts are not window
		// failures. Retrying or guessing a fallback here would either loop or
		// send a template the user did not need.
		n.log.WarnContext(ctx, "notify: text delivery failed",
			"user_id", userID,
			"to", maskPhone(phone),
			"error", err,
		)
		return fmt.Errorf("notify: text delivery: %w", err)
	}

	// The window is closed. Record the reason (code only, never the text) and
	// try the one configured template.
	n.audit(ctx, "notification_window_closed", userID, map[string]any{"code": 131047})

	if err := n.sender.SendTemplateMessage(attemptCtx, phone, n.template, n.language, []string{text}); err != nil {
		n.audit(ctx, "notification_template_failed", userID, map[string]any{
			"template": n.template,
			"error":    errorCode(err),
		})
		n.log.ErrorContext(ctx, "notify: recipient unreachable after template fallback",
			"user_id", userID,
			"to", maskPhone(phone),
			"error", err,
		)
		return fmt.Errorf("%w: template fallback failed: %v", conversation.ErrRecipientUnreachable, err)
	}

	n.audit(ctx, "notification_template_sent", userID, map[string]any{"template": n.template})
	return nil
}

func (n *Notifier) audit(ctx context.Context, action, userID string, fields map[string]any) {
	details, err := json.Marshal(fields)
	if err != nil {
		n.log.ErrorContext(ctx, "notify: marshal audit details", "error", err)
		return
	}
	if err := n.dir.AppendAudit(ctx, action, userID, details); err != nil {
		// A failed audit must not stop a user from being notified. It is
		// logged so the missing row is visible operationally.
		n.log.ErrorContext(ctx, "notify: append audit", "action", action, "error", err)
	}
}

func errorCode(err error) int {
	var apiErr *whatsapp.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return 0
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

// StoreDirectory is the production Directory backed by Postgres.
type StoreDirectory struct {
	Store *store.Store
}

// Phone resolves a user ID to the phone number stored on the user row.
func (d *StoreDirectory) Phone(ctx context.Context, userID string) (string, error) {
	if d == nil || d.Store == nil {
		return "", errors.New("notify: store directory has no store")
	}
	user, err := d.Store.Queries().GetUser(ctx, store.PgtypeUUID(userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errors.New("notify: user not found")
	}
	if err != nil {
		return "", fmt.Errorf("notify: load user: %w", err)
	}
	return user.Phone, nil
}

// AppendAudit writes one notification audit row.
func (d *StoreDirectory) AppendAudit(ctx context.Context, action, userID string, details []byte) error {
	if d == nil || d.Store == nil {
		return errors.New("notify: store directory has no store")
	}
	_, err := d.Store.Queries().AppendAudit(ctx, store.AppendAuditParams{
		Actor:      "system",
		Action:     action,
		EntityType: pgtype.Text{String: "user", Valid: true},
		EntityID:   pgtype.Text{String: userID, Valid: true},
		Details:    details,
	})
	if err != nil {
		return fmt.Errorf("notify: append audit: %w", err)
	}
	return nil
}

var _ conversation.Notifier = (*Notifier)(nil)
var _ Directory = (*StoreDirectory)(nil)
