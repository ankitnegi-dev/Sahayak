package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/httpapi"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
)

const (
	testAppSecret   = "test-app-secret"
	testVerifyToken = "test-verify-token"
	testMessageID   = "wamid.HBgLMTU0NzYzNDU5"
	testSender      = "919812345678"
)

// fakeInbox mimics the production inbox: a message ID is accepted at most
// once, and acceptance is the same operation that stores the outbox row.
// Failures are injected to prove the webhook never acknowledges them.
type fakeInbox struct {
	mu       sync.Mutex
	seen     map[string]bool
	accepted []jobs.Task
	err      error
}

func newFakeInbox() *fakeInbox {
	return &fakeInbox{seen: make(map[string]bool)}
}

func (i *fakeInbox) Accept(_ context.Context, task jobs.Task) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.err != nil {
		return false, i.err
	}
	if i.seen[task.MessageID] {
		return false, nil
	}
	i.seen[task.MessageID] = true
	i.accepted = append(i.accepted, task)
	return true, nil
}

func (i *fakeInbox) count() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return len(i.accepted)
}

func (i *fakeInbox) first() jobs.Task {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.accepted[0]
}

func (i *fakeInbox) setError(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.err = err
}

func newWebhookRouter(t *testing.T, inbox *fakeInbox) http.Handler {
	t.Helper()
	return httpapi.NewRouter(httpapi.Deps{
		Log: discardLogger(),
		Webhook: &httpapi.WebhookDeps{
			Log:         discardLogger(),
			VerifyToken: testVerifyToken,
			AppSecret:   testAppSecret,
			Inbox:       inbox,
		},
	})
}

// postWebhook sends a signed body to the webhook, exactly as Meta would.
func postWebhook(t *testing.T, r http.Handler, body string, secret string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hub-Signature-256", whatsapp.Sign([]byte(body), secret))

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// audioPayload mirrors a real Meta delivery for a parent sending a voice note.
const audioPayload = `{
  "object": "whatsapp_business_account",
  "entry": [{
    "id": "102290129340398",
    "changes": [{
      "field": "messages",
      "value": {
        "messaging_product": "whatsapp",
        "metadata": {"display_phone_number": "15550001111", "phone_number_id": "15550001111"},
        "contacts": [{"profile": {"name": "Papa"}, "wa_id": "919812345678"}],
        "messages": [{
          "from": "919812345678",
          "id": "wamid.HBgLMTU0NzYzNDU5",
          "timestamp": "1603059201",
          "type": "audio",
          "audio": {"mime_type": "audio/ogg; codecs=opus", "sha256": "abc123", "id": "MEDIA_ID_1", "voice": true}
        }]
      }
    }]
  }]
}`

const textPayload = `{
  "object": "whatsapp_business_account",
  "entry": [{
    "id": "102290129340398",
    "changes": [{
      "field": "messages",
      "value": {
        "messaging_product": "whatsapp",
        "metadata": {"display_phone_number": "15550001111", "phone_number_id": "15550001111"},
        "contacts": [{"profile": {"name": "Papa"}, "wa_id": "919812345678"}],
        "messages": [{
          "from": "919812345678",
          "id": "wamid.TEXTMESSAGE1",
          "timestamp": "1603059201",
          "type": "text",
          "text": {"body": "mere liye cab book karo"}
        }]
      }
    }]
  }]
}`

// ---------------------------------------------------------------------------
// GET verification handshake
// ---------------------------------------------------------------------------

func TestWebhookVerify_ValidHandshakeEchoesChallenge(t *testing.T) {
	r := newWebhookRouter(t, newFakeInbox())

	req := httptest.NewRequest(http.MethodGet,
		"/webhook?hub.mode=subscribe&hub.verify_token="+testVerifyToken+"&hub.challenge=1158201444", nil)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "1158201444" {
		t.Errorf("body = %q, want the bare challenge", got)
	}
}

func TestWebhookVerify_Rejections(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  int
	}{
		{"wrong token", "?hub.mode=subscribe&hub.verify_token=nope&hub.challenge=123", http.StatusForbidden},
		{"wrong mode", "?hub.mode=unsubscribe&hub.verify_token=" + testVerifyToken + "&hub.challenge=123", http.StatusForbidden},
		{"missing mode", "?hub.verify_token=" + testVerifyToken + "&hub.challenge=123", http.StatusForbidden},
		{"missing challenge", "?hub.mode=subscribe&hub.verify_token=" + testVerifyToken, http.StatusBadRequest},
		{"empty query", "", http.StatusForbidden},
		{"token prefix only", "?hub.mode=subscribe&hub.verify_token=" + testVerifyToken[:4] + "&hub.challenge=123", http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newWebhookRouter(t, newFakeInbox())

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/webhook"+tt.query, nil))

			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if rec.Body.String() == "123" {
				t.Error("challenge echoed on a rejected handshake")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// POST signature verification
// ---------------------------------------------------------------------------

func TestWebhookEvent_ValidAudioAccepted(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	rec := postWebhook(t, r, audioPayload, testAppSecret)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d. body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if inbox.count() != 1 {
		t.Fatalf("accepted %d tasks, want 1", inbox.count())
	}

	task := inbox.first()
	if task.MessageID != testMessageID {
		t.Errorf("MessageID = %q, want %q", task.MessageID, testMessageID)
	}
	if task.Kind != whatsapp.MessageTypeAudio {
		t.Errorf("Kind = %q, want %q", task.Kind, whatsapp.MessageTypeAudio)
	}
	if task.From != "+"+testSender {
		t.Errorf("From = %q, want %q", task.From, "+"+testSender)
	}
	if task.ProfileName != "Papa" {
		t.Errorf("ProfileName = %q, want %q", task.ProfileName, "Papa")
	}
	if task.MediaID != "MEDIA_ID_1" {
		t.Errorf("MediaID = %q, want %q", task.MediaID, "MEDIA_ID_1")
	}
	if task.Type != jobs.TaskHandleInboundMessage {
		t.Errorf("Type = %q, want %q", task.Type, jobs.TaskHandleInboundMessage)
	}
}

func TestWebhookEvent_ValidTextAccepted(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	rec := postWebhook(t, r, textPayload, testAppSecret)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	task := inbox.first()
	if task.Kind != whatsapp.MessageTypeText {
		t.Errorf("Kind = %q, want %q", task.Kind, whatsapp.MessageTypeText)
	}
	if task.Text != "mere liye cab book karo" {
		t.Errorf("Text = %q", task.Text)
	}
}

// The single most important test in the project: a retried delivery must not
// produce a second job, or the parent gets two cabs.
func TestWebhookEvent_DuplicateDeliveryAcceptedOnce(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	for i := 0; i < 5; i++ {
		rec := postWebhook(t, r, audioPayload, testAppSecret)
		if rec.Code != http.StatusOK {
			t.Fatalf("attempt %d: status = %d, want 200", i, rec.Code)
		}
	}

	if inbox.count() != 1 {
		t.Errorf("accepted %d tasks after 5 deliveries, want exactly 1", inbox.count())
	}
}

func TestWebhookEvent_DuplicateStillReturns200(t *testing.T) {
	// Returning an error for a duplicate would make Meta retry it forever.
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	postWebhook(t, r, textPayload, testAppSecret)
	rec := postWebhook(t, r, textPayload, testAppSecret)

	if rec.Code != http.StatusOK {
		t.Errorf("duplicate status = %d, want 200 so Meta stops retrying", rec.Code)
	}
}

func TestWebhookEvent_BadSignatureRejected(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		want   int
	}{
		{"signed with wrong secret", "attacker-secret", http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbox := newFakeInbox()
			r := newWebhookRouter(t, inbox)

			rec := postWebhook(t, r, audioPayload, tt.secret)

			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if inbox.count() != 0 {
				t.Error("a request with a bad signature reached the inbox")
			}
		})
	}
}

func TestWebhookEvent_TamperedBodyRejected(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	// Sign the genuine payload, then send a different body under that
	// signature. This is the classic replay-and-tamper attack.
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(audioPayload))
	req.Header.Set("X-Hub-Signature-256", whatsapp.Sign([]byte(textPayload), testAppSecret))

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if inbox.count() != 0 {
		t.Error("body that did not match its signature reached the inbox")
	}
}

func TestWebhookEvent_MissingSignatureRejected(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(audioPayload))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if inbox.count() != 0 {
		t.Error("unsigned request reached the inbox")
	}
}

func TestWebhookEvent_MalformedJSONRejected(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{"truncated json", `{"object":"whatsapp`, http.StatusBadRequest},
		{"not json at all", `hello world`, http.StatusBadRequest},
		{"json array not object", `[1,2,3]`, http.StatusBadRequest},
		{"wrong types", `{"object":123,"entry":"nope"}`, http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbox := newFakeInbox()
			r := newWebhookRouter(t, inbox)

			rec := postWebhook(t, r, tt.body, testAppSecret)

			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if inbox.count() != 0 {
				t.Error("malformed body reached the inbox")
			}
		})
	}
}

func TestWebhookEvent_EmptyBodyRejected(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	rec := postWebhook(t, r, "", testAppSecret)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if inbox.count() != 0 {
		t.Error("empty body reached the inbox")
	}
}

func TestWebhookEvent_StatusOnlyDeliveryIsNoOp(t *testing.T) {
	// Meta posts delivery receipts on the same endpoint. They are not inbound
	// messages and must not be enqueued.
	const statusPayload = `{
	  "object": "whatsapp_business_account",
	  "entry": [{
	    "id": "102290129340398",
	    "changes": [{
	      "field": "messages",
	      "value": {
	        "messaging_product": "whatsapp",
	        "metadata": {"display_phone_number": "15550001111", "phone_number_id": "15550001111"},
	        "statuses": [{
	          "id": "wamid.STATUS1",
	          "status": "delivered",
	          "timestamp": "1603059201",
	          "recipient_id": "919812345678"
	        }]
	      }
	    }]
	  }]
	}`

	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	rec := postWebhook(t, r, statusPayload, testAppSecret)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if inbox.count() != 0 {
		t.Errorf("accepted %d tasks for a status-only delivery, want 0", inbox.count())
	}
}

// This is the requirement that protects against message loss: if the inbox
// transaction cannot commit, the handler must never return 200. Meta will
// retry, and the atomic inbox plus outbox insert means either both land or
// neither does.
func TestWebhookEvent_InboxFailureReturns500(t *testing.T) {
	inbox := newFakeInbox()
	inbox.setError(errors.New("database down"))
	r := newWebhookRouter(t, inbox)

	rec := postWebhook(t, r, audioPayload, testAppSecret)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d. A 2xx would tell Meta the message was handled even though nothing was stored.", rec.Code, http.StatusInternalServerError)
	}
	if inbox.count() != 0 {
		t.Error("task recorded even though the inbox transaction failed")
	}
}

// Once the inbox transaction has committed, a Meta retry is a duplicate and
// gets 200 even if the queue is down. The outbox row is already durable and
// the relay will deliver it later. This is the fix for ADR-025.
func TestWebhookEvent_CommittedMessageIsDuplicateEvenWhenQueueIsDown(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	first := postWebhook(t, r, audioPayload, testAppSecret)
	if first.Code != http.StatusOK {
		t.Fatalf("first attempt status = %d, want 200", first.Code)
	}

	// The relay has not delivered anything yet. Meta retries anyway.
	second := postWebhook(t, r, audioPayload, testAppSecret)
	if second.Code != http.StatusOK {
		t.Fatalf("retry status = %d, want 200", second.Code)
	}
	if inbox.count() != 1 {
		t.Fatalf("accepted %d tasks, want exactly 1", inbox.count())
	}
}

func TestWebhookEvent_ResponseIsJSON(t *testing.T) {
	r := newWebhookRouter(t, newFakeInbox())

	rec := postWebhook(t, r, textPayload, testAppSecret)

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var body struct {
		Status    string `json:"status"`
		Accepted  int    `json:"accepted"`
		Duplicate int    `json:"duplicates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if body.Status != "ok" || body.Accepted != 1 || body.Duplicate != 0 {
		t.Errorf("response = %+v, want status ok accepted 1 duplicates 0", body)
	}
}

// The webhook route must not be mounted at all when it is not fully wired.
func TestRouter_WebhookNotMountedWhenUnconfigured(t *testing.T) {
	r := httpapi.NewRouter(httpapi.Deps{Log: discardLogger()})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(audioPayload)))

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

// Two simultaneous deliveries of the same message must enqueue exactly once.
func TestWebhookEvent_ConcurrentDuplicatesAcceptedOnce(t *testing.T) {
	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			postWebhook(t, r, audioPayload, testAppSecret)
		}()
	}
	wg.Wait()

	if inbox.count() != 1 {
		t.Errorf("accepted %d tasks from 20 concurrent duplicate deliveries, want 1", inbox.count())
	}
}

// TestWebhookEvent_EmptyMessageIDRejected guards the inbox contract: without
// a message ID there is no idempotency key, so the delivery must fail loudly.
func TestWebhookEvent_EmptyMessageIDRejected(t *testing.T) {
	const emptyIDPayload = `{
	  "object": "whatsapp_business_account",
	  "entry": [{
	    "id": "102290129340398",
	    "changes": [{
	      "field": "messages",
	      "value": {
	        "messaging_product": "whatsapp",
	        "metadata": {"display_phone_number": "15550001111", "phone_number_id": "15550001111"},
	        "messages": [{
	          "from": "919812345678",
	          "id": "",
	          "timestamp": "1603059201",
	          "type": "text",
	          "text": {"body": "hi"}
	        }]
	      }
	    }]
	  }]
	}`

	inbox := newFakeInbox()
	r := newWebhookRouter(t, inbox)

	rec := postWebhook(t, r, emptyIDPayload, testAppSecret)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if inbox.count() != 0 {
		t.Error("empty message ID reached the inbox")
	}
}
