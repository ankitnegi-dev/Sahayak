package conversation

import (
	"context"
	"errors"
	"fmt"
)

// ErrRecipientUnreachable means neither a free-form message nor the configured
// template could be delivered. The engine treats it as a permanent condition
// for the current request: waiting for an approval that cannot arrive would
// leave the parent stuck.
var ErrRecipientUnreachable = errors.New("conversation: recipient unreachable")

// Notifier sends a message to a user.
//
// Approval requests carry the destination and code separately so the transport
// can fill the approved approval template even when the 24-hour window is
// closed. A preformatted string would leave the template without the two
// values the child needs.
type Notifier interface {
	Notify(ctx context.Context, toUserID string, text string) error
	NotifyApproval(ctx context.Context, toUserID, destination, code string) error
}

// ApprovalMessage is the free-form text sent to a child. The approved
// template carries the same facts through its positional parameters.
func ApprovalMessage(destination, code string) string {
	return fmt.Sprintf(
		"Approval needed: ride to %s. Reply APPROVE %s or DENY %s. This request expires in 15 minutes.",
		destination, code, code)
}

// ApprovalNotification records one approval request in tests.
type ApprovalNotification struct {
	To          string
	Destination string
	Code        string
	Text        string
}

// FakeNotifier records notifications for tests.
type FakeNotifier struct {
	Messages  []Notification
	Approvals []ApprovalNotification
}

// Notification records one plain notification in tests.
type Notification struct {
	To   string
	Text string
}

// Notify implements Notifier.
func (f *FakeNotifier) Notify(_ context.Context, toUserID string, text string) error {
	f.Messages = append(f.Messages, Notification{To: toUserID, Text: text})
	return nil
}

// NotifyApproval implements Notifier.
func (f *FakeNotifier) NotifyApproval(_ context.Context, toUserID, destination, code string) error {
	text := ApprovalMessage(destination, code)
	f.Messages = append(f.Messages, Notification{To: toUserID, Text: text})
	f.Approvals = append(f.Approvals, ApprovalNotification{
		To:          toUserID,
		Destination: destination,
		Code:        code,
		Text:        text,
	})
	return nil
}

// compile-time assertion.
var _ Notifier = (*FakeNotifier)(nil)
