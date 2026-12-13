package seed_test

import (
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/seed"
	"github.com/stretchr/testify/require"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoad_DefaultsAndValidation(t *testing.T) {
	base := map[string]string{
		"SEED_PARENT_PHONE":   "+919800000001",
		"SEED_CHILD_PHONE":    "+919800000002",
		"SEED_PICKUP_ADDRESS": "12 Home Street",
		"SEED_DROP_ADDRESS":   "Temple Road",
	}
	opts, err := seed.Load(env(base))
	require.NoError(t, err)
	require.Equal(t, "hi", opts.Language)
	require.Equal(t, "ghar", opts.PickupLabel)
	require.Equal(t, "mandir", opts.DropLabel)

	missing := map[string]string{"SEED_PARENT_PHONE": "+919800000001"}
	_, err = seed.Load(env(missing))
	require.Error(t, err)

	bad := map[string]string{
		"SEED_PARENT_PHONE":   "919800000001",
		"SEED_CHILD_PHONE":    "+919800000002",
		"SEED_PICKUP_ADDRESS": "12 Home Street",
		"SEED_DROP_ADDRESS":   "Temple Road",
	}
	_, err = seed.Load(env(bad))
	require.ErrorIs(t, err, seed.ErrInvalidPhone)

	same := map[string]string{
		"SEED_PARENT_PHONE":   "+919800000001",
		"SEED_CHILD_PHONE":    "+919800000001",
		"SEED_PICKUP_ADDRESS": "12 Home Street",
		"SEED_DROP_ADDRESS":   "Temple Road",
	}
	_, err = seed.Load(env(same))
	require.Error(t, err)
}

func TestLoad_RejectsShortNumbers(t *testing.T) {
	values := map[string]string{
		"SEED_PARENT_PHONE":   "+1234567",
		"SEED_CHILD_PHONE":    "+919800000002",
		"SEED_PICKUP_ADDRESS": "12 Home Street",
		"SEED_DROP_ADDRESS":   "Temple Road",
	}
	_, err := seed.Load(env(values))
	require.ErrorIs(t, err, seed.ErrInvalidPhone)
}
