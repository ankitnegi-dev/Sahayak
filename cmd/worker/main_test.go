package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/config"
	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/stretchr/testify/require"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// A production worker without WhatsApp credentials must fail startup. Logging
// replies is a development convenience, never a production delivery path.
func TestBuildDelivery_ProductionRejectsMissingCredentials(t *testing.T) {
	cfg := config.Config{Env: "production"}

	sender, notifier, err := buildDelivery(cfg, nil, testLogger())
	require.Error(t, err)
	require.Nil(t, sender, "production must not select the log sender")
	require.Nil(t, notifier, "production must not select the fake notifier")
	require.Contains(t, err.Error(), "WHATSAPP_ACCESS_TOKEN")
	require.Contains(t, err.Error(), "WHATSAPP_PHONE_NUMBER_ID")
}

func TestBuildDelivery_ProductionRejectsMissingTemplates(t *testing.T) {
	cfg := config.Config{
		Env: "production",
		Secrets: config.Secrets{
			WhatsAppAccessToken: "token",
			WhatsAppPhoneID:     "1234567890",
		},
		WhatsApp: config.WhatsAppConfig{
			GraphVersion:     "v27.0",
			TemplateLanguage: "hi",
		},
	}

	sender, notifier, err := buildDelivery(cfg, nil, testLogger())
	require.Error(t, err)
	require.Nil(t, sender)
	require.Nil(t, notifier)
	require.Contains(t, err.Error(), "WHATSAPP_APPROVAL_TEMPLATE_NAME")
	require.Contains(t, err.Error(), "WHATSAPP_NOTICE_TEMPLATE_NAME")
}

func TestBuildDelivery_DevelopmentUsesLogFallback(t *testing.T) {
	cfg := config.Config{Env: "development"}

	sender, notifier, err := buildDelivery(cfg, nil, testLogger())
	require.NoError(t, err)
	require.IsType(t, logSender{}, sender)
	require.IsType(t, &conversation.FakeNotifier{}, notifier)
}
