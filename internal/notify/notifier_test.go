package notify_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/notify"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
	"github.com/stretchr/testify/require"
)

type auditEntry struct {
	Action  string
	UserID  string
	Details []byte
}

type fakeDirectory struct {
	mu      sync.Mutex
	phones  map[string]string
	audits  []auditEntry
	phoneOK bool
}

func newDirectory() *fakeDirectory {
	return &fakeDirectory{
		phones:  map[string]string{"child-1": "+919812345678", "parent-1": "+919800000001"},
		phoneOK: true,
	}
}

func (d *fakeDirectory) Phone(_ context.Context, userID string) (string, error) {
	if !d.phoneOK {
		return "", errors.New("lookup failed")
	}
	phone, ok := d.phones[userID]
	if !ok {
		return "", errors.New("unknown user")
	}
	return phone, nil
}

func (d *fakeDirectory) AppendAudit(_ context.Context, action, userID string, details []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.audits = append(d.audits, auditEntry{Action: action, UserID: userID, Details: details})
	return nil
}

func (d *fakeDirectory) auditActions() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.audits))
	for _, a := range d.audits {
		out = append(out, a.Action)
	}
	return out
}

type graphRecorder struct {
	mu       sync.Mutex
	requests []recordedRequest
	handler  func(r recordedRequest) (status int, body string)
}

type recordedRequest struct {
	Path   string
	Auth   string
	Method string
	Body   map[string]any
}

func (g *graphRecorder) serveHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	rec := recordedRequest{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Method: r.Method, Body: body}

	g.mu.Lock()
	g.requests = append(g.requests, rec)
	g.mu.Unlock()

	status, resp := g.handler(rec)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, resp)
}

func (g *graphRecorder) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.requests)
}

func (g *graphRecorder) at(i int) recordedRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requests[i]
}

func newNotifier(t *testing.T, handler func(recordedRequest) (int, string)) (*notify.Notifier, *graphRecorder, *fakeDirectory) {
	t.Helper()
	rec := &graphRecorder{handler: handler}
	srv := httptest.NewServer(http.HandlerFunc(rec.serveHTTP))
	t.Cleanup(srv.Close)

	client := whatsapp.NewClient("PHONE_NUMBER_ID", "test-token",
		whatsapp.WithBaseURL(srv.URL), whatsapp.WithHTTPClient(srv.Client()))
	dir := newDirectory()
	n, err := notify.New(client, dir, notify.Options{
		TemplateName:     "sahayak_service_update",
		TemplateLanguage: "hi",
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	require.NoError(t, err)
	return n, rec, dir
}

func textOK(recordedRequest) (int, string) {
	return http.StatusOK, `{"messages":[{"id":"wamid.OUT1"}]}`
}

func templateOK(recordedRequest) (int, string) {
	return http.StatusOK, `{"messages":[{"id":"wamid.OUT2"}]}`
}

func graphError(status, code int, message string) (int, string) {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "OAuthException",
			"code":    code,
			"error_data": map[string]any{
				"details": "test detail",
			},
		},
	})
	return status, string(body)
}

func TestNew_RejectsMissingConfiguration(t *testing.T) {
	client := whatsapp.NewClient("PHONE", "token")
	dir := newDirectory()

	_, err := notify.New(client, dir, notify.Options{TemplateLanguage: "hi"})
	require.Error(t, err, "empty template name must fail startup")

	_, err = notify.New(client, dir, notify.Options{TemplateName: "tpl"})
	require.Error(t, err, "empty template language must fail startup")

	_, err = notify.New(nil, dir, notify.Options{TemplateName: "tpl", TemplateLanguage: "hi"})
	require.Error(t, err, "missing sender must fail startup")
}

func TestNotifier_SuccessSendsText(t *testing.T) {
	n, rec, dir := newNotifier(t, func(r recordedRequest) (int, string) {
		return textOK(recordedRequest{})
	})

	err := n.Notify(context.Background(), "child-1", "Approval needed: code 123456")
	require.NoError(t, err)
	require.Equal(t, 1, rec.count())

	got := rec.at(0)
	require.Equal(t, "/PHONE_NUMBER_ID/messages", got.Path)
	require.Equal(t, "Bearer test-token", got.Auth, "token must travel in the Authorization header, not the URL")
	require.Equal(t, "text", got.Body["type"])
	require.Equal(t, "+919812345678", got.Body["to"])
	text, ok := got.Body["text"].(map[string]any)
	require.True(t, ok, "text must be an object")
	require.Equal(t, "Approval needed: code 123456", text["body"])
	require.Empty(t, dir.auditActions())
}

func TestNotifier_WindowClosedFallsBackToTemplate(t *testing.T) {
	n, rec, dir := newNotifier(t, func(r recordedRequest) (int, string) {
		if r.Body["type"] == "text" {
			return graphError(http.StatusBadRequest, 131047, "More than 24 hours have passed")
		}
		return templateOK(recordedRequest{})
	})

	msg := "Approval needed: code 123456"
	err := n.Notify(context.Background(), "child-1", msg)
	require.NoError(t, err)
	require.Equal(t, 2, rec.count())

	tmpl := rec.at(1)
	require.Equal(t, "template", tmpl.Body["type"])
	template, ok := tmpl.Body["template"].(map[string]any)
	require.True(t, ok, "template must be an object")
	require.Equal(t, "sahayak_service_update", template["name"])
	lang, ok := template["language"].(map[string]any)
	require.True(t, ok, "language must be an object")
	require.Equal(t, "hi", lang["code"])
	components, ok := template["components"].([]any)
	require.True(t, ok, "components must be an array")
	require.NotEmpty(t, components)
	body, ok := components[0].(map[string]any)
	require.True(t, ok, "component must be an object")
	params, ok := body["parameters"].([]any)
	require.True(t, ok, "parameters must be an array")
	require.NotEmpty(t, params)
	param, ok := params[0].(map[string]any)
	require.True(t, ok, "parameter must be an object")
	require.Equal(t, "text", param["type"])
	require.Equal(t, msg, param["text"])

	require.Contains(t, dir.auditActions(), "notification_window_closed")
	require.Contains(t, dir.auditActions(), "notification_template_sent")

	for _, a := range dir.audits {
		require.NotContains(t, string(a.Details), msg, "audit details must not contain message text")
		require.NotContains(t, string(a.Details), "+919812345678", "audit details must not contain a phone number")
	}
}

func TestNotifier_BothFailuresReturnUnreachable(t *testing.T) {
	n, rec, dir := newNotifier(t, func(r recordedRequest) (int, string) {
		if r.Body["type"] == "text" {
			return graphError(http.StatusBadRequest, 131047, "More than 24 hours have passed")
		}
		return graphError(http.StatusBadRequest, 132001, "template not approved")
	})

	err := n.Notify(context.Background(), "child-1", "Approval needed")
	require.Error(t, err)
	require.ErrorIs(t, err, conversation.ErrRecipientUnreachable)
	require.Equal(t, 2, rec.count())
	require.Contains(t, dir.auditActions(), "notification_template_failed")
}

func TestNotifier_429DoesNotRetryOrFallBack(t *testing.T) {
	n, rec, _ := newNotifier(t, func(r recordedRequest) (int, string) {
		return graphError(http.StatusTooManyRequests, 130429, "rate limit hit")
	})

	err := n.Notify(context.Background(), "child-1", "Approval needed")
	require.Error(t, err)
	require.NotErrorIs(t, err, conversation.ErrRecipientUnreachable)
	require.Equal(t, 1, rec.count(), "the notifier must make one attempt, not an internal retry loop")
}

func TestNotifier_TimeoutReturnsError(t *testing.T) {
	n, rec, _ := newNotifier(t, func(recordedRequest) (int, string) {
		time.Sleep(150 * time.Millisecond)
		return textOK(recordedRequest{})
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	err := n.Notify(ctx, "child-1", "Approval needed")
	require.Error(t, err)
	require.Equal(t, 1, rec.count())
}

func TestNotifier_MalformedSuccessBodyReturnsError(t *testing.T) {
	n, rec, _ := newNotifier(t, func(recordedRequest) (int, string) {
		return http.StatusOK, `<html>not json</html>`
	})

	err := n.Notify(context.Background(), "child-1", "Approval needed")
	require.Error(t, err)
	require.Equal(t, 1, rec.count())
}

func TestNotifier_UnknownUserFailsWithoutCallingGraph(t *testing.T) {
	n, rec, _ := newNotifier(t, func(recordedRequest) (int, string) {
		return textOK(recordedRequest{})
	})

	err := n.Notify(context.Background(), "missing-user", "hello")
	require.Error(t, err)
	require.Equal(t, 0, rec.count())
}

func TestNotifier_RejectsEmptyText(t *testing.T) {
	n, rec, _ := newNotifier(t, func(recordedRequest) (int, string) {
		return textOK(recordedRequest{})
	})

	err := n.Notify(context.Background(), "child-1", "   ")
	require.Error(t, err)
	require.Equal(t, 0, rec.count())
}

func TestNotifier_NeverLogsMessageText(t *testing.T) {
	var logs strings.Builder
	rec := &graphRecorder{handler: func(recordedRequest) (int, string) {
		return graphError(http.StatusBadRequest, 131047, "window closed")
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.serveHTTP))
	t.Cleanup(srv.Close)

	client := whatsapp.NewClient("PHONE_NUMBER_ID", "super-secret-token",
		whatsapp.WithBaseURL(srv.URL), whatsapp.WithHTTPClient(srv.Client()))
	n, err := notify.New(client, newDirectory(), notify.Options{
		TemplateName:     "sahayak_service_update",
		TemplateLanguage: "hi",
		Log:              slog.New(slog.NewTextHandler(&logs, nil)),
	})
	require.NoError(t, err)

	const secret = "my secret destination"
	_ = n.Notify(context.Background(), "child-1", secret)

	require.NotContains(t, logs.String(), secret)
	require.NotContains(t, logs.String(), "super-secret-token")
	require.NotContains(t, logs.String(), "+919812345678")
}
