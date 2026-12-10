package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
	"github.com/ankitnegi-dev/Sahayak/internal/whatsapp"
)

// maxWebhookBody caps the webhook request body. Meta payloads are a few KB, so
// a hard limit means a hostile sender cannot exhaust memory.
const maxWebhookBody = 1 << 20 // 1 MiB

// Inbox is the transactional inbox and outbox writer.
//
// Accept records the WhatsApp message ID and its outbox row in one database
// transaction. It returns false when the message ID was already accepted.
// The webhook does not know how the row is later delivered to the worker.
type Inbox interface {
	Accept(ctx context.Context, task jobs.Task) (bool, error)
}

// WebhookDeps are the collaborators the webhook handlers need.
//
// Every dependency is an interface declared in the package that uses it. The
// handlers do not know whether the inbox lives in Postgres or in a test fake.
// That is what makes them testable with no infrastructure.
type WebhookDeps struct {
	// Log receives structured events for every delivery.
	Log *slog.Logger

	// VerifyToken is the token chosen when registering the webhook with Meta.
	// Meta echoes it back during the GET handshake.
	VerifyToken string

	// AppSecret verifies the X-Hub-Signature-256 header. This is the App
	// Secret from the dashboard, NOT the access token.
	AppSecret string

	// Inbox atomically records the message and its unit of work.
	Inbox Inbox
}

// mountWebhook registers the GET verification route and the POST event route.
func mountWebhook(r chiRouter, deps WebhookDeps) {
	r.Get("/webhook", handleWebhookVerify(deps))
	r.Post("/webhook", handleWebhookEvent(deps))
}

// chiRouter is the subset of chi's router this package needs. Declaring it
// locally keeps mountWebhook testable without constructing a real chi.Mux.
type chiRouter interface {
	Get(pattern string, h http.HandlerFunc)
	Post(pattern string, h http.HandlerFunc)
}

// handleWebhookVerify implements Meta's GET verification handshake.
//
// Meta sends hub.mode, hub.verify_token and hub.challenge. We echo the
// challenge back, but only when the mode is "subscribe" and the token matches
// ours exactly. Echoing the challenge unconditionally would let anyone confirm
// that a domain is pointed at this service.
func handleWebhookVerify(deps WebhookDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()

		mode := q.Get("hub.mode")
		token := q.Get("hub.verify_token")
		challenge := q.Get("hub.challenge")

		if mode != "subscribe" {
			http.Error(w, "invalid hub.mode", http.StatusForbidden)
			return
		}

		if deps.VerifyToken == "" || token != deps.VerifyToken {
			http.Error(w, "invalid verify token", http.StatusForbidden)
			return
		}

		if challenge == "" {
			http.Error(w, "missing hub.challenge", http.StatusBadRequest)
			return
		}

		// Meta expects the bare challenge as the body, not JSON.
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, challenge)
	}
}

// handleWebhookEvent handles Meta's POST delivery of an inbound message.
//
// The order of operations is the most important part of Phase 7:
//
//  1. Read the RAW body. Signature verification must run on the exact bytes
//     Meta sent, before any JSON decoding.
//  2. Verify the signature. An unverified request never reaches business logic.
//  3. Decode and normalise.
//  4. Accept the message into the transactional inbox. This records the
//     message ID and its outbox row in one transaction.
//  5. Return 200.
//
// Response codes are chosen deliberately. A verified request, including a
// duplicate, returns 200: returning an error for a duplicate would make Meta
// retry it forever. A forged request returns 403: returning 500 would make Meta
// retry something that can never succeed. A temporary internal failure returns
// 500 so Meta retries, and the atomic inbox plus outbox means either both rows
// committed or neither did, so a retry is never swallowed.
func handleWebhookEvent(deps WebhookDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		log := deps.Log
		if log == nil {
			log = slog.Default()
		}

		if deps.Inbox == nil {
			log.ErrorContext(ctx, "webhook: not configured")
			http.Error(w, "webhook not configured", http.StatusServiceUnavailable)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody))
		if err != nil {
			log.WarnContext(ctx, "webhook: read body failed", "error", err)
			http.Error(w, "cannot read body", http.StatusBadRequest)
			return
		}

		// Verify before decoding. Everything below trusts this check.
		if err := whatsapp.VerifySignature(body, r.Header.Get("X-Hub-Signature-256"), deps.AppSecret); err != nil {
			log.WarnContext(ctx, "webhook: signature rejected",
				"error", err,
				"request_id", RequestIDFrom(ctx),
			)
			http.Error(w, "invalid signature", http.StatusForbidden)
			return
		}

		if len(body) == 0 {
			http.Error(w, "empty body", http.StatusBadRequest)
			return
		}

		var payload whatsapp.WebhookPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			log.WarnContext(ctx, "webhook: decode failed",
				"error", err,
				"request_id", RequestIDFrom(ctx),
			)
			http.Error(w, "malformed payload", http.StatusBadRequest)
			return
		}

		messages, err := whatsapp.Normalize(payload)
		if err != nil {
			log.WarnContext(ctx, "webhook: normalize failed",
				"error", err,
				"request_id", RequestIDFrom(ctx),
			)
			http.Error(w, "malformed payload", http.StatusBadRequest)
			return
		}

		accepted, duplicates := 0, 0
		for _, msg := range messages {
			// Without a message ID there is no idempotency key. Accepting it
			// would mean at-least-once delivery becomes at-least-twice, so
			// fail loudly and let Meta surface the malformed payload.
			if strings.TrimSpace(msg.ID) == "" {
				log.WarnContext(ctx, "webhook: message without id rejected",
					"type", msg.Type,
					"from", maskPhone(msg.From),
				)
				http.Error(w, "message id required", http.StatusBadRequest)
				return
			}

			ok, err := deps.Inbox.Accept(ctx, jobs.FromWhatsApp(msg))
			if err != nil {
				// The inbox transaction did not commit. Do NOT ack: a 200
				// tells Meta the message is handled. A 500 makes Meta retry,
				// and the atomic insert means the retry cannot be swallowed.
				log.ErrorContext(ctx, "webhook: inbox accept failed",
					"error", err,
					"message_id", msg.ID,
					"from", maskPhone(msg.From),
				)
				http.Error(w, "cannot record message", http.StatusInternalServerError)
				return
			}
			if !ok {
				duplicates++
				log.InfoContext(ctx, "webhook: duplicate ignored",
					"message_id", msg.ID,
					"from", maskPhone(msg.From),
				)
				continue
			}

			accepted++
			log.InfoContext(ctx, "webhook: message accepted",
				"message_id", msg.ID,
				"type", msg.Type,
				"from", maskPhone(msg.From),
			)
		}

		log.InfoContext(ctx, "webhook: delivery handled",
			"accepted", accepted,
			"duplicates", duplicates,
			"request_id", RequestIDFrom(ctx),
		)

		writeJSONStatus(w, http.StatusOK, map[string]any{
			"status":     "ok",
			"accepted":   accepted,
			"duplicates": duplicates,
		})
	}
}

// writeJSONStatus writes a JSON body with an explicit status code.
//
// The status must be set before the first write, otherwise Go implicitly sends
// 200 and ignores a later WriteHeader.
func writeJSONStatus(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// maskPhone hides the middle of a phone number so logs stay DPDP-friendly.
func maskPhone(phone string) string {
	if phone == "" {
		return ""
	}
	runes := []rune(phone)
	if len(runes) < 4 {
		return "****"
	}
	return string(runes[:2]) + strings.Repeat("*", len(runes)-4) + string(runes[len(runes)-2:])
}
