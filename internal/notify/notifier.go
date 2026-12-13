// Package notify implements business-initiated WhatsApp notifications.
//
// A free-form text can only be delivered inside the 24-hour customer service
// window. When Meta rejects it with error 131047, the notifier sends the
// configured, pre-approved template instead. Approval requests and plain
// notices use different templates because each needs different parameters.
// If the fallback also fails, the caller receives
// conversation.ErrRecipientUnreachable and can stop waiting for a reply that
// will never arrive.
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

// Template bodies that must exist in WhatsApp Manager, approved by Meta.
//
// Positional parameters follow Meta's rule that placeholders are numbered from
// 1 and values are supplied in placeholder order. The approval template takes
// the destination, then the code twice (once for APPROVE and once for DENY).
//
// Parameter rules come from Meta's Components page
// (https://developers.facebook.com/documentation/business-messaging/whatsapp/templates/components.md),
// which limits a template body to 1024 characters, and from the Cloud API
// rejection text "Param text cannot have new-line/tab characters or more than
// 4 consecutive spaces" (error code 100). Parameters are therefore collapsed
// to single spaces, trimmed and truncated to MaxTemplateParameterLength before
// they are sent. The approval code is never truncated.
const (
	ApprovalTemplateBody = "Sahayak approval needed: ride to {{1}}. Reply APPROVE {{2}} or DENY {{3}}. This request expires in 15 minutes."
	NoticeTemplateBody   = "Sahayak update: {{1}}. Reply to this message if you need help."
)

// MaxTemplateParameterLength is the documented maximum for one template text
// parameter. Meta's Components page limits the template body to 1024
// characters; a parameter that fits inside the body must stay within the same
// bound.
const MaxTemplateParameterLength = 1024

// SanitizeTemplateParameter makes a value safe for a template body parameter.
// It replaces every run of whitespace, including newlines and tabs, with one
// space, trims the ends and truncates the result to
// MaxTemplateParameterLength characters.
func SanitizeTemplateParameter(value string) string {
	return sanitizeTemplateParameter(value, MaxTemplateParameterLength)
}

func sanitizeTemplateParameter(value string, limit int) string {
	cleaned := strings.Join(strings.Fields(value), " ")
	if limit <= 0 {
		return cleaned
	}
	runes := []rune(cleaned)
	if len(runes) > limit {
		cleaned = string(runes[:limit])
	}
	return cleaned
}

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
	// ApprovalTemplateName is the approved template used when an approval
	// request falls outside the 24-hour window.
	ApprovalTemplateName string
	// NoticeTemplateName is the approved template used for ordinary notices.
	NoticeTemplateName string
	TemplateLanguage   string
	Timeout            time.Duration
	Log                *slog.Logger
}

// Notifier sends the messages the conversation engine produces for users.
type Notifier struct {
	sender           Sender
	dir              Directory
	approvalTemplate string
	noticeTemplate   string
	language         string
	timeout          time.Duration
	log              *slog.Logger
}

// DefaultTimeout bounds one notification attempt, including the template
// fallback. Both attempts share the same deadline so a slow Graph API cannot
// hold a conversation turn open indefinitely.
const DefaultTimeout = 10 * time.Second

// New returns a Notifier. Missing template configuration is rejected here,
// before the process starts serving traffic: a blank template name would only
// surface when a real child is outside the 24-hour window.
func New(sender Sender, dir Directory, opts Options) (*Notifier, error) {
	if sender == nil {
		return nil, errors.New("notify: sender is required")
	}
	if dir == nil {
		return nil, errors.New("notify: directory is required")
	}
	if strings.TrimSpace(opts.ApprovalTemplateName) == "" {
		return nil, errors.New("notify: approval template name is required")
	}
	if strings.TrimSpace(opts.NoticeTemplateName) == "" {
		return nil, errors.New("notify: notice template name is required")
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
		sender:           sender,
		dir:              dir,
		approvalTemplate: opts.ApprovalTemplateName,
		noticeTemplate:   opts.NoticeTemplateName,
		language:         opts.TemplateLanguage,
		timeout:          timeout,
		log:              log,
	}, nil
}

// Notify sends a plain notice, falling back to the approved notice template
// when the customer service window is closed.
func (n *Notifier) Notify(ctx context.Context, userID, text string) error {
	if strings.TrimSpace(userID) == "" {
		return errors.New("notify: user id is required")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("notify: message text is required")
	}
	return n.deliver(ctx, userID, text, n.noticeTemplate, []string{SanitizeTemplateParameter(text)})
}

// NotifyApproval asks a child to approve a ride. The free-form text and the
// approved template both contain the destination, the code and the exact
// reply instructions, so a closed window cannot drop the information the child
// needs to decide.
func (n *Notifier) NotifyApproval(ctx context.Context, userID, destination, code string) error {
	if strings.TrimSpace(userID) == "" {
		return errors.New("notify: user id is required")
	}
	if strings.TrimSpace(destination) == "" {
		return errors.New("notify: approval destination is required")
	}
	if strings.TrimSpace(code) == "" {
		return errors.New("notify: approval code is required")
	}
	text := conversation.ApprovalMessage(destination, code)
	// The code is generated by this service and must match byte for byte in
	// the child's reply. Sanitize it but never truncate it.
	templateCode := sanitizeTemplateParameter(code, 0)
	return n.deliver(ctx, userID, text, n.approvalTemplate, []string{
		SanitizeTemplateParameter(destination),
		templateCode,
		templateCode,
	})
}

// deliver sends text and, only for a closed window, one approved template.
func (n *Notifier) deliver(ctx context.Context, userID, text, template string, params []string) error {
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
	// try the one matching approved template.
	n.audit(ctx, "notification_window_closed", userID, map[string]any{"code": 131047})

	if err := n.sender.SendTemplateMessage(attemptCtx, phone, template, n.language, params); err != nil {
		n.audit(ctx, "notification_template_failed", userID, map[string]any{
			"template": template,
			"error":    errorCode(err),
		})
		n.log.ErrorContext(ctx, "notify: recipient unreachable after template fallback",
			"user_id", userID,
			"to", maskPhone(phone),
			"error", err,
		)
		return fmt.Errorf("%w: template fallback failed: %v", conversation.ErrRecipientUnreachable, err)
	}

	n.audit(ctx, "notification_template_sent", userID, map[string]any{"template": template})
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
