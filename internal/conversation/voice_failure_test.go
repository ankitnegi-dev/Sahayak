//go:build integration

package conversation

import (
	"context"
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestNotifyVoiceUnusable_NotifiesActiveChild(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	parentID := testutil.CreateUser(t, pool, "+919811110001", "parent")
	childID := testutil.CreateUser(t, pool, "+919811110002", "child")
	_, err := pool.Exec(ctx,
		"INSERT INTO family_links (child_id, parent_id, status) VALUES ($1, $2, 'active')",
		childID, parentID)
	require.NoError(t, err)

	notifier := &FakeNotifier{}
	engine := NewEngine(store.NewStore(pool), nil, nil, nil, notifier, nil)
	require.NoError(t, engine.NotifyVoiceUnusable(ctx, parentID))
	require.Len(t, notifier.Messages, 1)
	require.Equal(t, childID, notifier.Messages[0].To)
	require.Contains(t, notifier.Messages[0].Text, "3 baar samajh nahi aayi")
}

func TestNotifyVoiceUnusable_NoActiveChildIsAnError(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	parentID := testutil.CreateUser(t, pool, "+919811110001", "parent")
	notifier := &FakeNotifier{}
	engine := NewEngine(store.NewStore(pool), nil, nil, nil, notifier, nil)
	require.Error(t, engine.NotifyVoiceUnusable(ctx, parentID))
	require.Empty(t, notifier.Messages)
}
