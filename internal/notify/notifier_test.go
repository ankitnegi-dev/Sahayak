package notify_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		ApprovalTemplateName: "sahayak_approval_request",
		NoticeTemplateName:   "sahayak_notice",
		TemplateLanguage:     "hi",
		Log:                  slog.New(slog.NewTextHandler(io.Discard, nil)),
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

	valid := notify.Options{
		ApprovalTemplateName: "sahayak_approval_request",
		NoticeTemplateName:   "sahayak_notice",
		TemplateLanguage:     "hi",
	}

	_, err := notify.New(client, dir, notify.Options{NoticeTemplateName: "notice", TemplateLanguage: "hi"})
	require.Error(t, err, "empty approval template name must fail startup")

	_, err = notify.New(client, dir, notify.Options{ApprovalTemplateName: "approval", TemplateLanguage: "hi"})
	require.Error(t, err, "empty notice template name must fail startup")

	missingLanguage := valid
	missingLanguage.TemplateLanguage = ""
	_, err = notify.New(client, dir, missingLanguage)
	require.Error(t, err, "empty template language must fail startup")

	_, err = notify.New(nil, dir, valid)
	require.Error(t, err, "missing sender must fail startup")

	_, err = notify.New(client, nil, valid)
	require.Error(t, err, "missing directory must fail startup")
}

func TestNotifier_SuccessSendsText(t *testing.T) {
	n, rec, dir := newNotifier(t, func(r recordedRequest) (int, string) {
		return textOK(recordedRequest{})
	})

	err := n.Notify(context.Background(), "child-1", "Booking confirmed")
	require.NoError(t, err)
	require.Equal(t, 1, rec.count())

	got := rec.at(0)
	require.Equal(t, "/PHONE_NUMBER_ID/messages", got.Path)
	require.Equal(t, "Bearer test-token", got.Auth, "token must travel in the Authorization header, not the URL")
	require.Equal(t, "text", got.Body["type"])
	require.Equal(t, "+919812345678", got.Body["to"])
	text, ok := got.Body["text"].(map[string]any)
	require.True(t, ok, "text must be an object")
	require.Equal(t, "Booking confirmed", text["body"])
	require.Empty(t, dir.auditActions())
}

func TestNotifier_WindowClosedFallsBackToTemplate(t *testing.T) {
	n, rec, dir := newNotifier(t, func(r recordedRequest) (int, string) {
		if r.Body["type"] == "text" {
			return graphError(http.StatusBadRequest, 131047, "More than 24 hours have passed")
		}
		return templateOK(recordedRequest{})
	})

	msg := "Booking confirmed: your ride is on the way"
	err := n.Notify(context.Background(), "child-1", msg)
	require.NoError(t, err)
	require.Equal(t, 2, rec.count())

	tmpl := rec.at(1)
	require.Equal(t, "template", tmpl.Body["type"])
	template, ok := tmpl.Body["template"].(map[string]any)
	require.True(t, ok, "template must be an object")
	require.Equal(t, "sahayak_notice", template["name"])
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

// A closed window must not drop the code or the reply instructions from an
// approval request. The approval template is separate from the notice template
// because it carries the destination and code as three positional parameters.
func TestNotifier_ApprovalWindowClosedCarriesCodeAndInstructions(t *testing.T) {
	n, rec, dir := newNotifier(t, func(r recordedRequest) (int, string) {
		if r.Body["type"] == "text" {
			return graphError(http.StatusBadRequest, 131047, "More than 24 hours have passed")
		}
		return templateOK(recordedRequest{})
	})

	const destination = "IGI Airport Terminal 3"
	const code = "A1B2C3"

	err := n.NotifyApproval(context.Background(), "child-1", destination, code)
	require.NoError(t, err)
	require.Equal(t, 2, rec.count())

	text, ok := rec.at(0).Body["text"].(map[string]any)
	require.True(t, ok, "text must be an object")
	textBody, ok := text["body"].(string)
	require.True(t, ok, "text body must be a string")
	require.Contains(t, textBody, destination)
	require.Contains(t, textBody, "Reply APPROVE A1B2C3 or DENY A1B2C3")

	tmpl := rec.at(1)
	require.Equal(t, "template", tmpl.Body["type"])
	template, ok := tmpl.Body["template"].(map[string]any)
	require.True(t, ok, "template must be an object")
	require.Equal(t, "sahayak_approval_request", template["name"])

	params := templateParams(t, tmpl)
	require.Equal(t, []string{destination, code, code}, params,
		"destination, approve code and deny code must be sent in template order")

	rendered := renderTemplate(notify.ApprovalTemplateBody, params)
	require.Contains(t, rendered, destination)
	require.Contains(t, rendered, "Reply APPROVE A1B2C3 or DENY A1B2C3",
		"the approved template body must tell the child exactly how to reply")

	require.Contains(t, dir.auditActions(), "notification_window_closed")
	require.Contains(t, dir.auditActions(), "notification_template_sent")
	for _, a := range dir.audits {
		require.NotContains(t, string(a.Details), destination, "audit details must not contain the destination")
		require.NotContains(t, string(a.Details), code, "audit details must not contain the approval code")
		require.NotContains(t, string(a.Details), "+919812345678", "audit details must not contain a phone number")
	}
}

// The notice body must end with a fixed sentence, not a variable. A dangling
// variable would render as an empty tail in WhatsApp Manager and reads badly.
func TestNotifier_NoticeTemplateBodyEndsWithStaticHelpLine(t *testing.T) {
	const want = "Sahayak update: {{1}}. Reply to this message if you need help."
	require.Equal(t, want, notify.NoticeTemplateBody)
	require.False(t, strings.HasSuffix(notify.NoticeTemplateBody, "}}"))
	require.Equal(t, 1, strings.Count(notify.NoticeTemplateBody, "{{1}}"))
	require.Equal(t, 0, strings.Count(notify.NoticeTemplateBody, "{{2}}"))
}

// Meta rejects template parameters that contain newlines, tabs or more than
// four consecutive spaces. The notice template must receive one cleaned line.
func TestNotifier_NoticeTemplateParameterIsSanitized(t *testing.T) {
	n, rec, _ := newNotifier(t, func(r recordedRequest) (int, string) {
		if r.Body["type"] == "text" {
			return graphError(http.StatusBadRequest, 131047, "More than 24 hours have passed")
		}
		return templateOK(recordedRequest{})
	})

	msg := "  Booking\nconfirmed:\tyour ride   is on the way  "
	require.NoError(t, n.Notify(context.Background(), "child-1", msg))
	require.Equal(t, 2, rec.count())

	params := templateParams(t, rec.at(1))
	require.Equal(t, []string{"Booking confirmed: your ride is on the way"}, params)
}

// An address may arrive with a pasted newline or an unreasonable length. The
// destination parameter is cleaned and truncated, while the approval code is
// passed through in full.
func TestNotifier_ApprovalTemplateSanitizesDestinationAndKeepsCode(t *testing.T) {
	n, rec, _ := newNotifier(t, func(r recordedRequest) (int, string) {
		if r.Body["type"] == "text" {
			return graphError(http.StatusBadRequest, 131047, "More than 24 hours have passed")
		}
		return templateOK(recordedRequest{})
	})

	const code = "A1B2C3"
	longDestination := strings.Repeat("Very Long Address ", 200)
	destination := "IGI\nAirport\tTerminal   3\n" + longDestination

	require.NoError(t, n.NotifyApproval(context.Background(), "child-1", destination, code))
	require.Equal(t, 2, rec.count())

	params := templateParams(t, rec.at(1))
	require.Len(t, params, 3)
	require.NotContains(t, params[0], "\n")
	require.NotContains(t, params[0], "\t")
	require.NotContains(t, params[0], "  ")
	require.True(t, strings.HasPrefix(params[0], "IGI Airport Terminal 3 Very Long Address"),
		"the destination must keep its words in order, separated by single spaces")
	require.Equal(t, notify.MaxTemplateParameterLength, len([]rune(params[0])),
		"the destination must be truncated to the documented parameter length")
	require.Equal(t, []string{code, code}, params[1:],
		"the approval code must never be truncated")

	rendered := renderTemplate(notify.ApprovalTemplateBody, params)
	require.Contains(t, rendered, "Reply APPROVE A1B2C3 or DENY A1B2C3")
}

func templateParams(t *testing.T, req recordedRequest) []string {
	t.Helper()
	template, ok := req.Body["template"].(map[string]any)
	require.True(t, ok, "template must be an object")
	components, ok := template["components"].([]any)
	require.True(t, ok, "components must be an array")
	require.NotEmpty(t, components)
	body, ok := components[0].(map[string]any)
	require.True(t, ok, "component must be an object")
	raw, ok := body["parameters"].([]any)
	require.True(t, ok, "parameters must be an array")
	params := make([]string, 0, len(raw))
	for _, item := range raw {
		param, ok := item.(map[string]any)
		require.True(t, ok, "parameter must be an object")
		text, ok := param["text"].(string)
		require.True(t, ok, "parameter text must be a string")
		params = append(params, text)
	}
	return params
}

func renderTemplate(body string, params []string) string {
	for i, param := range params {
		body = strings.ReplaceAll(body, fmt.Sprintf("{{%d}}", i+1), param)
	}
	return body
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
		ApprovalTemplateName: "sahayak_approval_request",
		NoticeTemplateName:   "sahayak_notice",
		TemplateLanguage:     "hi",
		Log:                  slog.New(slog.NewTextHandler(&logs, nil)),
	})
	require.NoError(t, err)

	const secret = "my secret destination"
	_ = n.Notify(context.Background(), "child-1", secret)
	const approvalDestination = "secret airport terminal"
	const approvalCode = "SECRET1"
	_ = n.NotifyApproval(context.Background(), "child-1", approvalDestination, approvalCode)

	require.NotContains(t, logs.String(), secret)
	require.NotContains(t, logs.String(), approvalDestination)
	require.NotContains(t, logs.String(), approvalCode)
	require.NotContains(t, logs.String(), "super-secret-token")
	require.NotContains(t, logs.String(), "+919812345678")
}
