//go:build integration

// Package e2e exercises the whole delivery path: a signed Meta webhook, the
// transactional inbox and outbox, the real asynq worker, the in-memory voice
// pipeline, the conversation engine, child approval, and the booking.
//
// The Graph API and the ASR provider are fake HTTP servers, so the production
// clients, their headers and their payloads are exercised. The LLM extractor
// and the booking provider are fakes because Phase 7a deliberately does not
// call a real model or a real cab provider. Everything between the HTTP
// request and the database is real.
package e2e_test

import (
	"bytes"
	"context"
	"encoding/binary"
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

	"github.com/ankitnegi-dev/Sahayak/internal/app"
	"github.com/ankitnegi-dev/Sahayak/internal/asr"
	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/httpapi"
	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/logger"
	"github.com/ankitnegi-dev/Sahayak/internal/notify"
	"github.com/ankitnegi-dev/Sahayak/internal/outbox"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/seed"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/ankitnegi-dev/Sahayak/internal/testutil"
	"github.com/ankitnegi-dev/Sahayak/internal/voice"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
	"github.com/ankitnegi-dev/Sahayak/internal/worker"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	appSecret         = "e2e-app-secret"
	verifyToken       = "e2e-verify-token"
	graphToken        = "test-token"
	graphPhoneNumber  = "PHONE_NUMBER_ID"
	parentPhone       = "+919800001001"
	childPhone        = "+919800001002"
	parentWa          = "919800001001"
	childWa           = "919800001002"
	testASRKey        = "test-asr-key"
	testMediaID       = "MEDIA_E2E"
	testTranscript    = "ghar se IGI Airport Terminal 3"
	testDestination   = "IGI Airport Terminal 3"
	testApprovalReply = "Approved. The parent will confirm the ride."
)

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

type graphCall struct {
	Method   string
	Path     string
	To       string
	Type     string
	Text     string
	Template string
}

// fakeGraph is the WhatsApp Cloud API and CDN in one HTTP server. Media
// downloads and outbound messages are separate paths, as they are at Meta.
type fakeGraph struct {
	mu    sync.Mutex
	calls []graphCall
	audio []byte
}

func (g *fakeGraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/audio":
		// Meta's Media Download API requires the access token on the CDN
		// request, not only on the media-ID lookup.
		if r.Header.Get("Authorization") != "Bearer "+graphToken {
			http.Error(w, "missing media token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		if _, err := w.Write(g.audio); err != nil {
			return
		}
	case r.Method == http.MethodGet:
		// GET /{media-id} resolves a media ID. The CDN URL points back here.
		if r.Header.Get("Authorization") != "Bearer "+graphToken {
			http.Error(w, "missing api token", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/"+testMediaID {
			http.Error(w, "unknown media id", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"id":%q,"url":"http://%s/audio","mime_type":"audio/ogg; codecs=opus","file_size":%d}`,
			testMediaID, r.Host, len(g.audio)); err != nil {
			return
		}
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
		if r.Header.Get("Authorization") != "Bearer "+graphToken {
			http.Error(w, "missing send token", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/"+graphPhoneNumber+"/messages" {
			http.Error(w, "wrong phone number id", http.StatusNotFound)
			return
		}
		var body struct {
			To   string `json:"to"`
			Type string `json:"type"`
			Text struct {
				Body string `json:"body"`
			} `json:"text"`
			Template struct {
				Name string `json:"name"`
			} `json:"template"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		g.calls = append(g.calls, graphCall{
			Method:   r.Method,
			Path:     r.URL.Path,
			To:       body.To,
			Type:     body.Type,
			Text:     body.Text.Body,
			Template: body.Template.Name,
		})
		count := len(g.calls)
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"messages":[{"id":"wamid.OUT%d"}]}`, count); err != nil {
			return
		}
	default:
		http.Error(w, "unexpected graph request", http.StatusNotFound)
	}
}

func (g *fakeGraph) snapshot() []graphCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]graphCall, len(g.calls))
	copy(out, g.calls)
	return out
}

func (g *fakeGraph) countTo(to, contains string) int {
	n := 0
	for _, call := range g.snapshot() {
		if call.To == to && strings.Contains(call.Text, contains) {
			n++
		}
	}
	return n
}

func (g *fakeGraph) textsTo(to string) []string {
	var out []string
	for _, call := range g.snapshot() {
		if call.To == to {
			out = append(out, call.Text)
		}
	}
	return out
}

type graphSender struct{ client *whatsapp.Client }

func (s graphSender) SendText(ctx context.Context, to, text string) error {
	return s.client.SendTextMessage(ctx, to, text)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// lockedBuffer captures worker error logs from multiple goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// diagnosticRedactions are the values that must never appear in a timeout
// report. The stored errors are already sanitised; this is defence in depth
// for logs and for a future caller that forgets.
var diagnosticRedactions = []string{
	parentPhone, childPhone, parentWa, childWa,
	testTranscript, testDestination, testMediaID,
	graphToken, testASRKey, appSecret, verifyToken,
}

func redactDiagnostic(s string) string {
	return jobs.SanitizeError(errors.New(s), diagnosticRedactions...)
}

// diagnostics reads only the operational columns that are safe to print:
// status/counts/sanitised errors and audit action names. It never selects a
// task payload or a reply text.
type diagnostics struct {
	pool *pgxpool.Pool
	logs *lockedBuffer
}

func (d *diagnostics) report(ctx context.Context) []string {
	var lines []string
	add := func(format string, args ...any) {
		lines = append(lines, redactDiagnostic(fmt.Sprintf(format, args...)))
	}

	outboxRows, err := d.pool.Query(ctx,
		"SELECT status, attempts, last_error FROM message_outbox ORDER BY id DESC LIMIT 20")
	if err != nil {
		add("message_outbox query error: %v", err)
	} else {
		defer outboxRows.Close()
		for outboxRows.Next() {
			var status string
			var attempts int32
			var lastError pgtype.Text
			if scanErr := outboxRows.Scan(&status, &attempts, &lastError); scanErr != nil {
				add("message_outbox scan error: %v", scanErr)
				break
			}
			add("message_outbox status=%s attempts=%d last_error=%q", status, attempts, lastError.String)
		}
		if rowsErr := outboxRows.Err(); rowsErr != nil {
			add("message_outbox rows error: %v", rowsErr)
		}
	}

	jobRows, err := d.pool.Query(ctx,
		"SELECT state, attempts, last_error FROM worker_jobs ORDER BY updated_at DESC LIMIT 20")
	if err != nil {
		add("worker_jobs query error: %v", err)
	} else {
		defer jobRows.Close()
		for jobRows.Next() {
			var state string
			var attempts int32
			var lastError pgtype.Text
			if scanErr := jobRows.Scan(&state, &attempts, &lastError); scanErr != nil {
				add("worker_jobs scan error: %v", scanErr)
				break
			}
			add("worker_jobs state=%s attempts=%d last_error=%q", state, attempts, lastError.String)
		}
		if rowsErr := jobRows.Err(); rowsErr != nil {
			add("worker_jobs rows error: %v", rowsErr)
		}
	}

	auditRows, err := d.pool.Query(ctx,
		"SELECT action FROM audit_log ORDER BY id DESC LIMIT 20")
	if err != nil {
		add("audit_log query error: %v", err)
	} else {
		defer auditRows.Close()
		for auditRows.Next() {
			var action string
			if scanErr := auditRows.Scan(&action); scanErr != nil {
				add("audit_log scan error: %v", scanErr)
				break
			}
			add("audit_log action=%s", action)
		}
		if rowsErr := auditRows.Err(); rowsErr != nil {
			add("audit_log rows error: %v", rowsErr)
		}
	}

	for _, line := range strings.Split(strings.TrimSpace(d.logs.String()), "\n") {
		if line != "" {
			add("worker log: %s", line)
		}
	}
	return lines
}

// waitFor polls because the worker is a separate asynq process consuming from
// Redis. It fails the test instead of skipping when the work never arrives.
// The diagnostic report runs on timeout only; the polling deadline is fixed.
func waitFor(t *testing.T, diag *diagnostics, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if diag != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, line := range diag.report(ctx) {
			t.Log(line)
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// postWebhook sends a body signed exactly as Meta signs it.
func postWebhook(t *testing.T, baseURL string, payload []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/webhook", bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hub-Signature-256", whatsapp.Sign(payload, appSecret))

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "webhook response: %s", string(body))
}

func messagePayload(t *testing.T, id, from, kind, text, mediaID string) []byte {
	t.Helper()

	message := map[string]any{
		"from":      from,
		"id":        id,
		"timestamp": fmt.Sprintf("%d", time.Now().Unix()),
	}
	switch kind {
	case "text":
		message["type"] = "text"
		message["text"] = map[string]any{"body": text}
	case "audio":
		message["type"] = "audio"
		message["audio"] = map[string]any{
			"mime_type": "audio/ogg; codecs=opus",
			"id":        mediaID,
			"voice":     true,
		}
	}
	payload := map[string]any{
		"object": "whatsapp_business_account",
		"entry": []any{map[string]any{
			"id": "102290129340398",
			"changes": []any{map[string]any{
				"field": "messages",
				"value": map[string]any{
					"messaging_product": "whatsapp",
					"metadata": map[string]any{
						"display_phone_number": "15550001111",
						"phone_number_id":      "15550001111",
					},
					"contacts": []any{map[string]any{
						"profile": map[string]any{"name": "Test"},
						"wa_id":   from,
					}},
					"messages": []any{message},
				},
			}},
		}},
	}
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	return encoded
}

// silentWAV builds a valid one-second PCM WAV file. The content is silence:
// the fake ASR ignores it, but ffmpeg really decodes it, so the test exercises
// the same conversion path as production.
func silentWAV() []byte {
	const rate = 16000
	pcm := make([]byte, rate*2)
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(36+len(pcm)))
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1)
	binary.LittleEndian.PutUint16(header[22:24], 1)
	binary.LittleEndian.PutUint32(header[24:28], rate)
	binary.LittleEndian.PutUint32(header[28:32], rate*2)
	binary.LittleEndian.PutUint16(header[32:34], 2)
	binary.LittleEndian.PutUint16(header[34:36], 16)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(len(pcm)))
	return append(header, pcm...)
}

func TestEndToEnd_WebhookVoiceApprovalBooking(t *testing.T) {
	pool := testutil.Postgres(t)
	testutil.CleanDB(t, pool)
	redisOpt := testutil.Redis(t)
	ctx := context.Background()

	workerLogs := &lockedBuffer{}
	workerLog := logger.NewWithWriter(logger.Options{Environment: "production", Level: "error"}, workerLogs)
	diag := &diagnostics{pool: pool, logs: workerLogs}

	// Use the same seed command the README tells a developer to run. It
	// creates the parent, the child, two saved places and the active link.
	st := store.NewStore(pool)
	seeded, err := seed.Run(ctx, st, seed.Options{
		ParentPhone:   parentPhone,
		ChildPhone:    childPhone,
		Language:      "hi",
		PickupLabel:   "ghar",
		PickupAddress: "12 Home Street",
		DropLabel:     "mandir",
		DropAddress:   "Temple Road",
	})
	require.NoError(t, err)
	parentID := seeded.ParentID
	require.NotEmpty(t, seeded.ChildID)

	graph := &fakeGraph{audio: silentWAV()}
	graphServer := httptest.NewServer(graph)
	t.Cleanup(graphServer.Close)

	// The fake ASR provider is a real HTTP endpoint, so the production Sarvam
	// client and its multipart encoding are exercised.
	asrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("api-subscription-key") != testASRKey {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		if _, _, err := r.FormFile("file"); err != nil {
			http.Error(w, "missing file", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"request_id":"asr-1","transcript":%q,"language_code":"hi-IN"}`, testTranscript); err != nil {
			return
		}
	}))
	t.Cleanup(asrServer.Close)

	client := whatsapp.NewClient(graphPhoneNumber, graphToken, whatsapp.WithBaseURL(graphServer.URL))
	clock := fixedClock{now: time.Date(2026, 1, 1, 6, 30, 0, 0, time.UTC)}

	notifier, err := notify.New(client, &notify.StoreDirectory{Store: st}, notify.Options{
		ApprovalTemplateName: "sahayak_approval_request",
		NoticeTemplateName:   "sahayak_notice",
		TemplateLanguage:     "hi",
		Log:                  discardLogger(),
	})
	require.NoError(t, err)

	checker := safety.NewChecker(st, clock, safety.DefaultConfig())
	booker := &conversation.FakeBooker{}
	engine := conversation.NewEngine(st, llm.FakeExtractor{}, booker, checker, notifier, clock)

	pipeline, err := voice.New(voice.Options{
		Media:             client,
		Converter:         &asr.FFmpeg{Timeout: 15 * time.Second},
		Transcriber:       asr.NewSarvam(asr.SarvamConfig{APIKey: testASRKey, Endpoint: asrServer.URL, LanguageCode: "hi-IN", Timeout: 10 * time.Second}),
		MinConfidence:     0.6,
		MaxDuration:       2 * time.Minute,
		DownloadTimeout:   10 * time.Second,
		ConvertTimeout:    15 * time.Second,
		TranscribeTimeout: 10 * time.Second,
	})
	require.NoError(t, err)

	handler := worker.NewHandler(worker.Options{
		Store:         st,
		Processor:     engine,
		Resolver:      app.NewPhoneResolver(st),
		Sender:        graphSender{client: client},
		Approvals:     engine,
		Voice:         pipeline,
		VoiceFailures: engine,
		Log:           workerLog,
		JobLease:      time.Minute,
		JobTimeout:    30 * time.Second,
	})

	srv := worker.NewServer(worker.ServerOptions{
		Redis:             redisOpt,
		Handler:           handler,
		Concurrency:       1,
		RetryBaseDelay:    10 * time.Millisecond,
		RetryMaxDelay:     100 * time.Millisecond,
		ShutdownTimeout:   10 * time.Second,
		TaskCheckInterval: 10 * time.Millisecond,
		Log:               workerLog,
	})
	srv.Start()
	t.Cleanup(func() {
		srv.Shutdown()
		require.NoError(t, srv.Wait())
	})

	asynqClient := asynq.NewClient(redisOpt)
	t.Cleanup(func() { require.NoError(t, asynqClient.Close()) })
	relay := outbox.NewRelay(st, jobs.NewAsynqPublisher(asynqClient, 3), workerLog)

	// pump publishes every pending outbox row, retrying until the database
	// clock and the Go clock agree on "due".
	pump := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			result, err := relay.DrainOnce(ctx)
			require.NoError(t, err)
			if result.Sent > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("outbox row was never published")
	}

	webhook := httptest.NewServer(httpapi.NewRouter(httpapi.Deps{
		Log: discardLogger(),
		Webhook: &httpapi.WebhookDeps{
			Log:         discardLogger(),
			VerifyToken: verifyToken,
			AppSecret:   appSecret,
			Inbox:       outbox.NewInbox(st),
		},
	}))
	t.Cleanup(webhook.Close)

	// 1. The parent sends a voice note for an unsaved destination. The real
	//    worker downloads it, ffmpeg converts it, Sarvam transcribes it, and
	//    the engine asks the child for approval.
	postWebhook(t, webhook.URL, messagePayload(t, "wamid.E2E_VOICE", parentWa, "audio", "", testMediaID))
	pump()

	waitFor(t, diag, "the child to receive the approval request", func() bool {
		return graph.countTo(childPhone, "Approval needed") == 1
	})
	approvalTexts := graph.textsTo(childPhone)
	require.Len(t, approvalTexts, 1)
	require.Contains(t, approvalTexts[0], testDestination)
	require.Contains(t, approvalTexts[0], "Reply APPROVE")
	require.Equal(t, 0, countRows(t, pool, "SELECT count(*) FROM orders"))

	// The notification is sent inside the approval transaction, so the row
	// may become visible just after the Graph call. Wait for the commit
	// instead of assuming it.
	code := approvalCodeFrom(t, approvalTexts[0])
	waitFor(t, diag, "the pending approval to commit", func() bool {
		status, ok := readApprovalStatus(pool, code)
		return ok && status == "pending"
	})

	// 2. The child replies with the code. The child ID is the verified sender,
	//    the decision commits, and both the child acknowledgement and the
	//    parent confirmation are sent exactly once.
	postWebhook(t, webhook.URL, messagePayload(t, "wamid.E2E_APPROVE", childWa, "text", "APPROVE "+code, ""))
	pump()

	waitFor(t, diag, "the parent to be asked to confirm", func() bool {
		return graph.countTo(parentPhone, "Kya yeh sahi hai") == 1
	})
	waitFor(t, diag, "the child acknowledgement", func() bool {
		return graph.countTo(childPhone, testApprovalReply) == 1
	})
	waitFor(t, diag, "the approval decision to commit", func() bool {
		status, ok := readApprovalStatus(pool, code)
		return ok && status == "approved"
	})
	require.Equal(t, 0, countRows(t, pool, "SELECT count(*) FROM orders"))

	// 3. The parent confirms. The engine books, the order is stored once, and
	//    the parent receives one booking reply.
	postWebhook(t, webhook.URL, messagePayload(t, "wamid.E2E_CONFIRM", parentWa, "text", "haan", ""))
	pump()

	waitFor(t, diag, "the booking reply", func() bool {
		return graph.countTo(parentPhone, "book ho gaya") == 1
	})
	require.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM orders"))
	require.Equal(t, 1, booker.BookCalls, "the booker must be called once")
	var drop string
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT drop_location FROM orders WHERE user_id = $1", parentID).Scan(&drop))
	require.Equal(t, testDestination, drop)

	// 4. Meta retries both decisions with the same message IDs. The inbox
	//    rejects them as duplicates, so there is no second job, no second
	//    message and no second order.
	postWebhook(t, webhook.URL, messagePayload(t, "wamid.E2E_APPROVE", childWa, "text", "APPROVE "+code, ""))
	postWebhook(t, webhook.URL, messagePayload(t, "wamid.E2E_CONFIRM", parentWa, "text", "haan", ""))

	require.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM orders"))
	require.Equal(t, 1, booker.BookCalls)
	require.Equal(t, 1, graph.countTo(childPhone, testApprovalReply))
	require.Equal(t, 1, graph.countTo(parentPhone, "Kya yeh sahi hai"))
	require.Equal(t, 1, graph.countTo(parentPhone, "book ho gaya"))
	require.Equal(t, 3, countRows(t, pool, "SELECT count(*) FROM processed_messages"))
	require.Equal(t, 3, countRows(t, pool, "SELECT count(*) FROM message_outbox"))
	require.Equal(t, 3, countRows(t, pool, "SELECT count(*) FROM message_outbox WHERE sent_at IS NOT NULL"))

	// At-least-once delivery can also redeliver the asynq job after the
	// webhook was deduplicated. The worker guard must make that a no-op.
	require.NoError(t, handler.Process(ctx, jobs.Task{
		Type:       jobs.TaskHandleInboundMessage,
		MessageID:  "wamid.E2E_CONFIRM",
		From:       parentPhone,
		Kind:       "text",
		Text:       "haan",
		ReceivedAt: time.Now().UTC(),
	}))
	require.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM orders"))
	require.Equal(t, 1, booker.BookCalls)
	require.Equal(t, 1, graph.countTo(parentPhone, "book ho gaya"))

	// Meta prepends the business country code when an outbound number has no
	// plus, so every send must use the stored E.164 form.
	for _, call := range graph.snapshot() {
		require.True(t, strings.HasPrefix(call.To, "+"),
			"outbound recipient %q must be E.164 with a leading plus", call.To)
	}
}

func approvalCodeFrom(t *testing.T, message string) string {
	t.Helper()
	const marker = "APPROVE "
	index := strings.Index(message, marker)
	require.GreaterOrEqual(t, index, 0, "approval message must contain the reply command")
	rest := message[index+len(marker):]
	if space := strings.IndexByte(rest, ' '); space >= 0 {
		return rest[:space]
	}
	require.NotEmpty(t, rest)
	return rest
}

// readApprovalStatus returns ok=false until the approval row is visible.
func readApprovalStatus(pool *pgxpool.Pool, code string) (string, bool) {
	var status string
	if err := pool.QueryRow(context.Background(),
		"SELECT status FROM approvals WHERE short_code = $1", code).Scan(&status); err != nil {
		return "", false
	}
	return status, true
}

func countRows(t *testing.T, pool *pgxpool.Pool, query string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), query).Scan(&n))
	return n
}

// A timeout report must never echo message text, phone numbers or tokens.
// Stored errors are sanitised before they reach the database; this covers the
// diagnostic formatter itself so a future caller cannot regress that.
func TestDiagnostics_RedactsPrivateValues(t *testing.T) {
	raw := fmt.Sprintf(
		"worker log: send to %s (%s) failed for %q with token %s and secret %s",
		parentPhone, childWa, testTranscript, graphToken, appSecret,
	)
	got := redactDiagnostic(raw)
	for _, secret := range []string{parentPhone, childWa, testTranscript, graphToken, appSecret} {
		require.NotContains(t, got, secret)
	}
	require.Contains(t, got, "[redacted]")
}
