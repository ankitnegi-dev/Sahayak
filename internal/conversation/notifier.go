package conversation

import (
	"context"
	"errors"
)

// ErrRecipientUnreachable means neither a free-form message nor the configured
// template could be delivered. The engine treats it as a permanent condition
// for the current request: waiting for an approval that cannot arrive would
// leave the parent stuck.
var ErrRecipientUnreachable = errors.New("conversation: recipient unreachable")

// Notifier sends a message to a user.
type Notifier interface {
	Notify(ctx context.Context, toUserID string, text string) error
}

// FakeNotifier records notifications for tests.
type FakeNotifier struct {
	Messages []struct {
		To   string
		Text string
	}
}

// Notify implements Notifier.
func (f *FakeNotifier) Notify(_ context.Context, toUserID string, text string) error {
	f.Messages = append(f.Messages, struct {
		To   string
		Text string
	}{To: toUserID, Text: text})
	return nil
}

// compile-time assertion.
var _ Notifier = (*FakeNotifier)(nil)
