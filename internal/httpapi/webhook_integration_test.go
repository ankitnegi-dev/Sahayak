//go:build integration

package httpapi_test

import (
	"net/http"
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/httpapi"
	"github.com/ankitnegi-dev/Sahayak/internal/outbox"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/stretchr/testify/require"
)

// A real Postgres failure during accept must reach the handler as a non-2xx.
// Returning 2xx would tell Meta the message was stored while the inbox
// transaction never committed.
func TestWebhookEvent_RealPostgresFailureReturns500(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)

	r := httpapi.NewRouter(httpapi.Deps{
		Log: discardLogger(),
		Webhook: &httpapi.WebhookDeps{
			Log:         discardLogger(),
			VerifyToken: testVerifyToken,
			AppSecret:   testAppSecret,
			Inbox:       outbox.NewInbox(store.NewStore(pool)),
		},
	})

	// The pool is closed before the request, so the inbox insert fails the
	// same way it would when Postgres is unreachable.
	pool.Close()

	rec := postWebhook(t, r, audioPayload, testAppSecret)
	require.Equal(t, http.StatusInternalServerError, rec.Code,
		"a failed inbox transaction must not be acknowledged with 2xx")
}
