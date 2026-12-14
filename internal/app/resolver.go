package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/ankitnegi-dev/Sahayak/internal/identity"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5"
)

// ErrUnknownSender means the verified WhatsApp number has no user row.
var ErrUnknownSender = identity.ErrUnknownSender

// PhoneResolver maps a WhatsApp number to a user.
//
// Step 3 wraps this with the unknown-sender rate limit and the one polite
// reply. Keeping the lookup itself small makes that policy testable on its own.
type PhoneResolver struct {
	store *store.Store
}

// NewPhoneResolver returns a resolver backed by the users table.
func NewPhoneResolver(s *store.Store) *PhoneResolver {
	return &PhoneResolver{store: s}
}

// ResolveUser implements the worker resolver contract.
func (r *PhoneResolver) ResolveUser(ctx context.Context, phone string) (string, string, error) {
	user, err := r.store.Queries().GetUserByPhone(ctx, identity.CanonicalPhone(phone))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrUnknownSender
	}
	if err != nil {
		return "", "", fmt.Errorf("lookup user by phone: %w", err)
	}
	return user.ID.String(), user.Role, nil
}
