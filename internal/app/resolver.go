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
//
// A child is a known sender only while at least one family link is active. A
// pending invite and a revoked link are both treated as unknown for now, so
// the child sees the same reply as a number with no account and the reply
// cannot reveal family status. Parents are not gated on a link.
func (r *PhoneResolver) ResolveUser(ctx context.Context, phone string) (string, string, error) {
	user, err := r.store.Queries().GetUserByPhone(ctx, identity.CanonicalPhone(phone))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrUnknownSender
	}
	if err != nil {
		return "", "", fmt.Errorf("lookup user by phone: %w", err)
	}

	if user.Role == "child" {
		links, err := r.store.Queries().ListFamilyLinks(ctx, user.ID)
		if err != nil {
			return "", "", fmt.Errorf("list family links: %w", err)
		}
		for _, link := range links {
			if link.ChildID == user.ID && link.Status == "active" {
				return user.ID.String(), user.Role, nil
			}
		}
		return "", "", ErrUnknownSender
	}

	return user.ID.String(), user.Role, nil
}
