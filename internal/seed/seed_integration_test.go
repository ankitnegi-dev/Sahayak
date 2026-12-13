//go:build integration

package seed_test

import (
	"context"
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/seed"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestSeed_RunIsIdempotent(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	opts := seed.Options{
		ParentPhone:   "+919800000001",
		ChildPhone:    "+919800000002",
		Language:      "hi",
		PickupLabel:   "ghar",
		PickupAddress: "12 Home Street",
		DropLabel:     "mandir",
		DropAddress:   "Temple Road",
	}

	first, err := seed.Run(ctx, store.NewStore(pool), opts)
	require.NoError(t, err)
	second, err := seed.Run(ctx, store.NewStore(pool), opts)
	require.NoError(t, err)
	require.Equal(t, first.ParentID, second.ParentID)
	require.Equal(t, first.ChildID, second.ChildID)

	countRows := func(table string) int {
		t.Helper()
		var n int
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		return n
	}
	require.Equal(t, 2, countRows("users"))
	require.Equal(t, 2, countRows("saved_places"))
	require.Equal(t, 1, countRows("family_links"))

	var parentPhone, childPhone, status string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT p.phone, c.phone, f.status FROM family_links f "+
			"JOIN users p ON p.id = f.parent_id JOIN users c ON c.id = f.child_id").Scan(
		&parentPhone, &childPhone, &status))
	require.Equal(t, opts.ParentPhone, parentPhone)
	require.Equal(t, opts.ChildPhone, childPhone)
	require.Equal(t, "active", status)

	var role string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT role FROM users WHERE phone = $1", opts.ParentPhone).Scan(&role))
	require.Equal(t, "parent", role)
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT role FROM users WHERE phone = $1", opts.ChildPhone).Scan(&role))
	require.Equal(t, "child", role)
}
