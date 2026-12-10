package whatsapp_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
)

func jsonUnmarshal(body string, v any) error { return json.Unmarshal([]byte(body), v) }

func decode(t *testing.T, body string) whatsapp.WebhookPayload {
	t.Helper()
	var p whatsapp.WebhookPayload
	if err := jsonUnmarshal(body, &p); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return p
}

const audioFixture = `{
  "object": "whatsapp_business_account",
  "entry": [{"id": "1", "changes": [{"field": "messages", "value": {
    "messaging_product": "whatsapp",
    "metadata": {"display_phone_number": "15550001111", "phone_number_id": "15550001111"},
    "contacts": [{"profile": {"name": "Papa"}, "wa_id": "919812345678"}],
    "messages": [{"from": "919812345678", "id": "wamid.A1", "timestamp": "1603059201",
      "type": "audio",
      "audio": {"mime_type": "audio/ogg; codecs=opus", "sha256": "abc", "id": "MEDIA1", "voice": true}}]
  }}]}]
}`

const textFixture = `{
  "object": "whatsapp_business_account",
  "entry": [{"id": "1", "changes": [{"field": "messages", "value": {
    "messaging_product": "whatsapp",
    "metadata": {"display_phone_number": "15550001111", "phone_number_id": "15550001111"},
    "contacts": [{"profile": {"name": "Maa"}, "wa_id": "919876543210"}],
    "messages": [{"from": "919876543210", "id": "wamid.T1", "timestamp": "1603059201",
      "type": "text", "text": {"body": "ghar bulao"}}]
  }}]}]
}`

func TestNormalize_Audio(t *testing.T) {
	msgs, err := whatsapp.Normalize(decode(t, audioFixture))
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}

	msg := msgs[0]
	if msg.Type != whatsapp.MessageTypeAudio {
		t.Errorf("Type = %q, want %q", msg.Type, whatsapp.MessageTypeAudio)
	}
	if msg.MediaID != "MEDIA1" {
		t.Errorf("MediaID = %q, want MEDIA1", msg.MediaID)
	}
	if msg.MimeType != "audio/ogg; codecs=opus" {
		t.Errorf("MimeType = %q", msg.MimeType)
	}
	if msg.ProfileName != "Papa" {
		t.Errorf("ProfileName = %q, want Papa", msg.ProfileName)
	}
	want := time.Unix(1603059201, 0).UTC()
	if !msg.Timestamp.Equal(want) {
		t.Errorf("Timestamp = %v, want %v", msg.Timestamp, want)
	}
}

func TestNormalize_Text(t *testing.T) {
	msgs, err := whatsapp.Normalize(decode(t, textFixture))
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	if msgs[0].Text != "ghar bulao" {
		t.Errorf("Text = %q", msgs[0].Text)
	}
}

// Meta sends several messages in one delivery. All must be normalised.
func TestNormalize_MultipleMessagesInOneDelivery(t *testing.T) {
	const fixture = `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[
	  {"field":"messages","value":{"messaging_product":"whatsapp","contacts":[
	    {"profile":{"name":"Papa"},"wa_id":"919812345678"}],
	    "messages":[
	      {"from":"919812345678","id":"wamid.1","timestamp":"1603059201","type":"text","text":{"body":"one"}},
	      {"from":"919812345678","id":"wamid.2","timestamp":"1603059202","type":"text","text":{"body":"two"}},
	      {"from":"919812345678","id":"wamid.3","timestamp":"1603059203","type":"text","text":{"body":"three"}}]}}]}]}`

	msgs, err := whatsapp.Normalize(decode(t, fixture))
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3", len(msgs))
	}
	for i, want := range []string{"wamid.1", "wamid.2", "wamid.3"} {
		if msgs[i].ID != want {
			t.Errorf("msgs[%d].ID = %q, want %q", i, msgs[i].ID, want)
		}
	}
}

func TestNormalize_EmptyAndIrrelevantPayloads(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"no entries", `{"object":"whatsapp_business_account","entry":[]}`},
		{"status only", `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[{"field":"messages","value":{"statuses":[{"id":"s1","status":"delivered"}]}}]}]}`},
		{"non messages field", `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[{"field":"account_update","value":{}}]}]}`},
		{"empty value", `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[{"field":"messages","value":{}}]}]}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msgs, err := whatsapp.Normalize(decode(t, tt.body))
			if err != nil {
				t.Fatalf("Normalize() error = %v, want nil", err)
			}
			if len(msgs) != 0 {
				t.Errorf("got %d messages, want 0", len(msgs))
			}
		})
	}
}

// A message with no ID cannot be deduplicated, so it must be reported rather
// than silently dropped. Losing a parent's message is worse than a 400.
func TestNormalize_MessageWithoutIDIsAnError(t *testing.T) {
	const fixture = `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[
	  {"field":"messages","value":{"messaging_product":"whatsapp","messages":[
	    {"from":"919812345678","id":"","timestamp":"1603059201","type":"text","text":{"body":"hi"}}]}}]}]}`

	_, err := whatsapp.Normalize(decode(t, fixture))
	if !errors.Is(err, whatsapp.ErrMalformedPayload) {
		t.Errorf("Normalize() error = %v, want ErrMalformedPayload", err)
	}
}

func TestNormalize_UnknownTypeBecomesUnsupported(t *testing.T) {
	// Meta adds message types regularly. An unknown one must degrade, not crash.
	const fixture = `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[
	  {"field":"messages","value":{"messaging_product":"whatsapp","messages":[
	    {"from":"919812345678","id":"wamid.X","timestamp":"1603059201","type":"some_future_type"}]}}]}]}`

	msgs, err := whatsapp.Normalize(decode(t, fixture))
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	if msgs[0].Type != whatsapp.MessageTypeUnsupported {
		t.Errorf("Type = %q, want %q", msgs[0].Type, whatsapp.MessageTypeUnsupported)
	}
}

func TestNormalize_BadTimestampDoesNotError(t *testing.T) {
	const fixture = `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[
	  {"field":"messages","value":{"messaging_product":"whatsapp","messages":[
	    {"from":"919812345678","id":"wamid.T","timestamp":"not-a-timestamp","type":"text","text":{"body":"hi"}}]}}]}]}`

	msgs, err := whatsapp.Normalize(decode(t, fixture))
	if err != nil {
		t.Fatalf("Normalize() error = %v, want nil for a bad timestamp", err)
	}
	if !msgs[0].Timestamp.IsZero() {
		t.Errorf("Timestamp = %v, want zero time", msgs[0].Timestamp)
	}
}

func TestNormalize_ReplyToMessage(t *testing.T) {
	const fixture = `{"object":"whatsapp_business_account","entry":[{"id":"1","changes":[
	  {"field":"messages","value":{"messaging_product":"whatsapp","messages":[
	    {"from":"919812345678","id":"wamid.R","timestamp":"1603059201","type":"text","text":{"body":"haan"},
	     "context":{"from":"15550001111","id":"wamid.PREV"}}]}}]}]}`

	msgs, err := whatsapp.Normalize(decode(t, fixture))
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	if msgs[0].ReplyToMessageID != "wamid.PREV" {
		t.Errorf("ReplyToMessageID = %q, want wamid.PREV", msgs[0].ReplyToMessageID)
	}
	if msgs[0].IsForwarded {
		t.Error("IsForwarded = true for a reply with a context ID")
	}
}
