// Package seed creates or updates the local family used by the demo.
//
// The command is idempotent: running it twice leaves one parent, one child,
// the same saved places and one active family link. It never deletes data.
package seed

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5/pgtype"
)

// e164 is deliberately strict: a leading plus, a non-zero first digit and 8 to
// 15 digits total. WhatsApp sends numbers without the plus, but the users
// table stores E.164 so the lookup is unambiguous.
var e164 = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// ErrInvalidPhone is returned for a number that is not E.164.
var ErrInvalidPhone = errors.New("seed: phone must be E.164, for example +919812345678")

// Options is the fully validated seed input.
type Options struct {
	ParentPhone   string
	ChildPhone    string
	Language      string
	PickupLabel   string
	PickupAddress string
	DropLabel     string
	DropAddress   string
}

// Result reports the IDs the seed touched. It is useful for a human and for
// tests that verify idempotency.
type Result struct {
	ParentID string
	ChildID  string
}

// Load reads seed values from the environment. Required values are the two
// E.164 numbers and two addresses; labels and language have safe defaults.
func Load(getenv func(string) string) (Options, error) {
	if getenv == nil {
		return Options{}, errors.New("seed: environment getter is required")
	}
	opts := Options{
		ParentPhone:   strings.TrimSpace(getenv("SEED_PARENT_PHONE")),
		ChildPhone:    strings.TrimSpace(getenv("SEED_CHILD_PHONE")),
		Language:      strings.TrimSpace(getenv("SEED_LANGUAGE")),
		PickupLabel:   strings.TrimSpace(getenv("SEED_PICKUP_LABEL")),
		PickupAddress: strings.TrimSpace(getenv("SEED_PICKUP_ADDRESS")),
		DropLabel:     strings.TrimSpace(getenv("SEED_DROP_LABEL")),
		DropAddress:   strings.TrimSpace(getenv("SEED_DROP_ADDRESS")),
	}
	if opts.Language == "" {
		opts.Language = "hi"
	}
	if opts.PickupLabel == "" {
		opts.PickupLabel = "ghar"
	}
	if opts.DropLabel == "" {
		opts.DropLabel = "mandir"
	}
	if err := opts.Validate(); err != nil {
		return Options{}, err
	}
	return opts, nil
}

// Validate checks that both numbers are E.164, both are different, and both
// addresses are present. Empty addresses would create a place the engine can
// never resolve.
func (o Options) Validate() error {
	if !e164.MatchString(o.ParentPhone) {
		return fmt.Errorf("%w: parent %q", ErrInvalidPhone, o.ParentPhone)
	}
	if !e164.MatchString(o.ChildPhone) {
		return fmt.Errorf("%w: child %q", ErrInvalidPhone, o.ChildPhone)
	}
	if o.ParentPhone == o.ChildPhone {
		return errors.New("seed: parent and child phones must differ")
	}
	if strings.TrimSpace(o.PickupAddress) == "" || strings.TrimSpace(o.DropAddress) == "" {
		return errors.New("seed: SEED_PICKUP_ADDRESS and SEED_DROP_ADDRESS are required")
	}
	if strings.EqualFold(o.PickupLabel, o.DropLabel) {
		return errors.New("seed: pickup and drop labels must differ")
	}
	return nil
}

// Run writes the family in one transaction. Every write is an upsert, so a
// second run updates the same rows instead of creating duplicates.
func Run(ctx context.Context, st *store.Store, opts Options) (Result, error) {
	if st == nil {
		return Result{}, errors.New("seed: store is required")
	}
	if err := opts.Validate(); err != nil {
		return Result{}, err
	}

	var result Result
	err := st.WithTx(ctx, func(q *store.Queries) error {
		parent, err := q.UpsertUser(ctx, store.UpsertUserParams{
			Phone:    opts.ParentPhone,
			Role:     "parent",
			Language: opts.Language,
		})
		if err != nil {
			return fmt.Errorf("seed: upsert parent: %w", err)
		}
		child, err := q.UpsertUser(ctx, store.UpsertUserParams{
			Phone:    opts.ChildPhone,
			Role:     "child",
			Language: opts.Language,
		})
		if err != nil {
			return fmt.Errorf("seed: upsert child: %w", err)
		}

		for _, place := range []struct{ label, address string }{
			{opts.PickupLabel, opts.PickupAddress},
			{opts.DropLabel, opts.DropAddress},
		} {
			if _, err := q.UpsertSavedPlace(ctx, store.UpsertSavedPlaceParams{
				UserID:  parent.ID,
				Label:   place.label,
				Address: place.address,
				Lat:     pgtype.Float8{},
				Lng:     pgtype.Float8{},
			}); err != nil {
				return fmt.Errorf("seed: upsert place %q: %w", place.label, err)
			}
		}

		if _, err := q.LinkFamily(ctx, store.LinkFamilyParams{
			ChildID:  child.ID,
			ParentID: parent.ID,
			Status:   "active",
		}); err != nil {
			return fmt.Errorf("seed: link family: %w", err)
		}

		result.ParentID = parent.ID.String()
		result.ChildID = child.ID.String()
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}
