//go:build integration

package conversation

import (
	"context"
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/stretchr/testify/require"
)

// A message can be processed again after the engine transaction committed but
// before the worker sent the reply. The marker written in that transaction must
// turn the replay into a read of the stored reply, not a second conversation
// turn with a contradictory answer.
func TestEngine_ReplayedMessageReturnsStoredReply(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	ctx := context.Background()

	userID := testutil.CreateUser(t, pool, "+919812345678", "parent")
	_, err := pool.Exec(ctx,
		"INSERT INTO saved_places (user_id, label, address) VALUES ($1, 'ghar', '123 Main St'), ($1, 'mandir', 'Temple Rd')",
		userID)
	require.NoError(t, err)

	booker := &FakeBooker{}
	engine := NewEngine(store.NewStore(pool), llm.FakeExtractor{}, booker,
		&PermissiveSafety{}, &FakeNotifier{}, nil)

	_, err = engine.HandleMessage(ctx, "wamid.TURN1", userID, "ghar se mandir jaana hai")
	require.NoError(t, err)

	booked, err := engine.HandleMessage(ctx, "wamid.TURN2", userID, "haan")
	require.NoError(t, err)
	require.Contains(t, booked.Text, "book ho gaya")
	require.Equal(t, 1, booker.BookCalls, "the confirmation must book once")

	replay, err := engine.HandleMessage(ctx, "wamid.TURN2", userID, "haan")
	require.NoError(t, err)
	require.Equal(t, booked.Text, replay.Text,
		"a replayed message id must return the reply stored in the engine transaction")
	require.Equal(t, 1, booker.BookCalls, "a replay must not run the booker again")

	var orderCount int
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM orders WHERE user_id = $1", userID).Scan(&orderCount))
	require.Equal(t, 1, orderCount, "a replay must not create a second order")

	var storedReply string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT reply_text FROM conversation_turns WHERE message_id = $1",
		"wamid.TURN2").Scan(&storedReply))
	require.Equal(t, booked.Text, storedReply)
}
