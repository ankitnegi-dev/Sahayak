// Package limits manages a user's spending and booking limits.
package limits

import (
	"context"
	"fmt"

	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
)

// SetKillSwitch turns the kill switch on or off for a user and returns the
// value read back from the database.
//
// If the user has no limits row, the UPSERT creates one with the conservative
// defaults from safety.DefaultConfig. Toggling an existing row only changes
// kill_switch, so custom caps and hours are preserved.
func SetKillSwitch(ctx context.Context, s *store.Store, userID string, on bool) (store.Limit, error) {
	defaults := safety.DefaultConfig()
	var row store.Limit

	err := s.WithTx(ctx, func(q *store.Queries) error {
		rows, err := q.SetKillSwitch(ctx, store.SetKillSwitchParams{
			UserID:            store.PgtypeUUID(userID),
			PerRideCapPaise:   defaults.DefaultPerRideCapPaise,
			DailyCapPaise:     defaults.DefaultDailyCapPaise,
			AllowedHoursStart: int16(defaults.DefaultAllowedHoursStart),
			AllowedHoursEnd:   int16(defaults.DefaultAllowedHoursEnd),
			KillSwitch:        on,
		})
		if err != nil {
			return fmt.Errorf("set kill switch: %w", err)
		}
		if rows == 0 {
			return fmt.Errorf("set kill switch: no limits row affected")
		}

		row, err = q.GetLimits(ctx, store.PgtypeUUID(userID))
		if err != nil {
			return fmt.Errorf("read limits: %w", err)
		}
		if row.KillSwitch != on {
			return fmt.Errorf("kill switch read-back = %v, want %v", row.KillSwitch, on)
		}
		return nil
	})
	if err != nil {
		return store.Limit{}, err
	}
	return row, nil
}
