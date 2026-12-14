package conversation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ankitnegi-dev/Sahayak/internal/conversation/replies"
	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Reply is what the engine returns to the caller.
type Reply struct {
	Text string
}

// Engine drives a conversation. It is the single entry point for handling a
// user message.
type Engine struct {
	store     *store.Store
	extractor llm.Extractor
	booker    Booker
	safety    safety.SafetyChecker
	notifier  Notifier
	clock     safety.Clock
}

// NewEngine returns an Engine with the given collaborators.
func NewEngine(s *store.Store, extractor llm.Extractor, booker Booker, safetyChecker safety.SafetyChecker, notifier Notifier, clock safety.Clock) *Engine {
	if clock == nil {
		clock = safety.RealClock{}
	}
	if safetyChecker == nil {
		safetyChecker = PermissiveSafety{}
	}
	if notifier == nil {
		notifier = &FakeNotifier{}
	}
	return &Engine{
		store:     s,
		extractor: extractor,
		booker:    booker,
		safety:    safetyChecker,
		notifier:  notifier,
		clock:     clock,
	}
}

// newRequestID generates a random 16-byte hex string for use as a request ID.
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms.
		return hex.EncodeToString([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
	}
	return hex.EncodeToString(b[:])
}

// recordBookingRequest records that a request reached the safety check. It
// must run inside the same transaction as the state change and with the
// injected clock. The insert is idempotent, so corrections and re-checks of
// the same request do not add rows.
func recordBookingRequest(ctx context.Context, q *store.Queries, userID, requestID string, now time.Time) error {
	return q.RecordBookingRequest(ctx, store.RecordBookingRequestParams{
		UserID:    pgtypeUUID(userID),
		RequestID: requestID,
		CreatedAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
}

// errTurnAlreadyClaimed aborts a concurrent duplicate turn. The transaction is
// rolled back and the caller reads the reply committed by the winner.
var errTurnAlreadyClaimed = errors.New("conversation: turn already claimed")

// Handle processes one user message and returns a reply.
//
// It has no message ID and therefore no replay marker. The worker uses
// HandleMessage, which records the turn in the same transaction as the state
// change.
func (e *Engine) Handle(ctx context.Context, userID string, text string) (Reply, error) {
	return e.handle(ctx, "", userID, text)
}

// HandleMessage processes one inbound WhatsApp message identified by messageID.
//
// The turn marker is inserted inside the state-change transaction. If the same
// message ID is handled again after that transaction committed, the stored
// reply is returned without running the extractor, safety check or booker.
func (e *Engine) HandleMessage(ctx context.Context, messageID, userID, text string) (Reply, error) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return Reply{}, errors.New("conversation: message id is required")
	}
	return e.handle(ctx, messageID, userID, text)
}

func (e *Engine) handle(ctx context.Context, messageID, userID, text string) (Reply, error) {
	if messageID != "" {
		turn, err := e.store.Queries().GetConversationTurn(ctx, messageID)
		switch {
		case err == nil:
			return Reply{Text: turn.ReplyText}, nil
		case errors.Is(err, pgx.ErrNoRows):
			// The first processing attempt has not committed yet.
		default:
			return Reply{}, fmt.Errorf("conversation: load turn: %w", err)
		}
	}

	now := e.clock.Now()

	// Phase 1: single transaction for state machine + place resolution + intent.
	var reply Reply
	var nextState State
	var replyText string
	var cc ConversationContext
	var intent llm.Intent
	var lang replies.Language
	var state State
	var needsBooking bool
	var bookingDeepLink string

	err := e.store.WithTx(ctx, func(q *store.Queries) (cbErr error) {
		if messageID != "" {
			rows, insertErr := q.InsertConversationTurn(ctx, store.InsertConversationTurnParams{
				MessageID: messageID,
				UserID:    pgtypeUUID(userID),
			})
			if insertErr != nil {
				return fmt.Errorf("conversation: claim turn: %w", insertErr)
			}
			if rows == 0 {
				return errTurnAlreadyClaimed
			}
			defer func() {
				if cbErr != nil {
					return
				}
				markerReply := reply.Text
				if markerReply == "" {
					markerReply = replyText
				}
				if markerReply == "" && needsBooking {
					markerReply = replies.RenderBookingBeingChecked(lang)
				}
				if markerReply == "" {
					cbErr = errors.New("conversation: turn has no reply")
					return
				}
				rows, updateErr := q.SetConversationTurnReply(ctx, store.SetConversationTurnReplyParams{
					MessageID: messageID,
					ReplyText: markerReply,
				})
				if updateErr != nil {
					cbErr = fmt.Errorf("conversation: store turn reply: %w", updateErr)
					return
				}
				if rows != 1 {
					cbErr = fmt.Errorf("conversation: store turn reply: %d rows", rows)
				}
			}()
		}

		// Load or create conversation.
		convo, err := q.GetConversationForUpdate(ctx, pgtypeUUID(userID))
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("conversation: load: %w", err)
			}
			convo, err = q.CreateConversation(ctx, pgtypeUUID(userID))
			if err != nil {
				return fmt.Errorf("conversation: create: %w", err)
			}
		}

		cc, err = UnmarshalContext(convo.Context)
		if err != nil {
			return fmt.Errorf("conversation: unmarshal context: %w", err)
		}

		// Timeout check for collecting states.
		if IsTimedOut(State(convo.State), cc.LastPromptAt, now) {
			convo.State = string(StateIdle)
			cc = ConversationContext{TimedOut: true}
		}

		// Active ride timeout: move to idle after 3 hours.
		if State(convo.State) == StateActiveRide && !cc.LastPromptAt.IsZero() && now.Sub(cc.LastPromptAt) > ActiveRideTimeout {
			convo.State = string(StateIdle)
			if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
				Actor:      userID,
				Action:     "active_ride_timeout",
				EntityType: pgtypeText("conversation"),
				EntityID:   pgtypeText(userID),
				Details:    []byte("{}"),
			}); auditErr != nil {
				return fmt.Errorf("append audit: %w", auditErr)
			}
			cc = ConversationContext{}
		}

		// Booking timeout: if a booking has been pending too long, move to idle
		// for reconciliation. The order stays in its current state (confirmed
		// or booked) and Phase 9 reconciliation will handle it.
		if State(convo.State) == StateBooking && !cc.LastPromptAt.IsZero() && now.Sub(cc.LastPromptAt) > BookingTimeout {
			convo.State = string(StateIdle)
			if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
				Actor:      userID,
				Action:     "booking_timeout_needs_reconcile",
				EntityType: pgtypeText("conversation"),
				EntityID:   pgtypeText(userID),
				Details:    []byte("{}"),
			}); auditErr != nil {
				return fmt.Errorf("append audit: %w", auditErr)
			}
			cc = ConversationContext{}
		}

		state = State(convo.State)

		// Load user for language.
		user, err := q.GetUser(ctx, pgtypeUUID(userID))
		if err != nil {
			return fmt.Errorf("conversation: load user: %w", err)
		}
		lang = replies.FromUserLanguage(user.Language)

		// Load saved places.
		places, err := q.ListSavedPlaces(ctx, pgtypeUUID(userID))
		if err != nil {
			return fmt.Errorf("conversation: load places: %w", err)
		}

		// Extract intent.
		convoCtxJSON, marshalErr := json.Marshal(cc)
		if marshalErr != nil {
			return fmt.Errorf("marshal context: %w", marshalErr)
		}
		contextStr := fmt.Sprintf("state=%s %s", state, string(convoCtxJSON))
		intent, err = e.extractor.Extract(ctx, text, contextStr)
		if err != nil {
			return fmt.Errorf("conversation: extract intent: %w", err)
		}
		if !isValidIntent(intent) {
			intent = llm.Intent{Action: llm.ActionUnknown, Confidence: 0}
		}

		// One active ride at a time: every message except cancel and help is
		// refused BEFORE place resolution or clarification. The 3-hour
		// active_ride timeout and the 5-minute booking timeout above already
		// ran, so an expired conversation is not trapped here.
		if (state == StateActiveRide || state == StateBooking) &&
			intent.Action != llm.ActionCancel && intent.Action != llm.ActionHelp {
			nextState = state
			if state == StateBooking {
				replyText = replies.RenderBookingInProgress(lang)
			} else {
				replyText = replies.RenderAlreadyBooked(lang)
			}
			convo.State = string(nextState)
			cc.LastPromptAt = now
			marshaled, marshalErr := cc.Marshal()
			if marshalErr != nil {
				return fmt.Errorf("marshal context: %w", marshalErr)
			}
			convo.Context = marshaled
			if _, upsertErr := q.UpsertConversation(ctx, store.UpsertConversationParams{
				UserID:  pgtypeUUID(userID),
				State:   convo.State,
				Context: convo.Context,
			}); upsertErr != nil {
				return fmt.Errorf("upsert conversation: %w", upsertErr)
			}
			if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
				Actor:      userID,
				Action:     "message_handled",
				EntityType: pgtypeText("conversation"),
				EntityID:   pgtypeText(userID),
				Details:    []byte("{}"),
			}); auditErr != nil {
				return fmt.Errorf("append audit: %w", auditErr)
			}
			reply = Reply{Text: replyText}
			return nil
		}

		// Reset context on a new booking request from an active or terminal state.
		// Do NOT reset from idle, because idle may still be mid-clarification.
		if intent.Action == llm.ActionBookRide && (state == StateActiveRide || state == StateCompleted || state == StateCancelled || state == StateError) {
			cc = ConversationContext{}
		}

		// Resolve places from intent into context.

		pickupFailed := false
		dropFailed := false
		if intent.Pickup != "" {
			if p, err := ResolvePlace(intent.Pickup, places); err == nil {
				if p.Address != "" {
					cc.Pickup = p.Address
				} else {
					cc.Pickup = p.Label
				}
				cc.PickupPlaceID = uuidToString(p.ID)
			} else if isCommand(intent.Pickup) {
				// Commands are never stored as places. Don't count, don't accept.
			} else if looksLikeAddress(intent.Pickup) || (cc.ClarifyAttempts > 0 && len(strings.TrimSpace(intent.Pickup)) >= 3) {
				// Accept as unsaved place.
				cc.Pickup = intent.Pickup
				cc.PickupPlaceID = ""
			} else {
				pickupFailed = true
			}
		}

		if intent.Drop != "" {
			if p, err := ResolvePlace(intent.Drop, places); err == nil {
				if p.Address != "" {
					cc.Drop = p.Address
				} else {
					cc.Drop = p.Label
				}
				cc.DropPlaceID = uuidToString(p.ID)
			} else if isCommand(intent.Drop) {
				// Commands are never stored as places. Don't count, don't accept.
			} else if looksLikeAddress(intent.Drop) || (cc.ClarifyAttempts > 0 && len(strings.TrimSpace(intent.Drop)) >= 3) {
				// Accept as unsaved place.
				cc.Drop = intent.Drop
				cc.DropPlaceID = ""
			} else {
				dropFailed = true
			}
		}

		// Handle clarification if needed.
		if pickupFailed || dropFailed {
			cc.ClarifyAttempts++
			if cc.ClarifyAttempts >= 3 {
				reply = Reply{Text: replies.RenderTooManyAttempts(lang)}
				cc = ConversationContext{}
				convo.State = string(StateIdle)
				cc.LastPromptAt = now
				return e.persist(ctx, q, userID, convo, cc, "clarification_exhausted", intent, StateIdle)
			}
			// Ask about the first unresolved place.
			if pickupFailed {
				reply = Reply{Text: replies.RenderClarifyPlace(lang, intent.Pickup)}
				convo.State = string(StateAwaitingPickup)
			} else {
				reply = Reply{Text: replies.RenderClarifyPlace(lang, intent.Drop)}
				if cc.Pickup != "" {
					convo.State = string(StateAwaitingDrop)
				} else {
					convo.State = string(StateAwaitingPickup)
				}
			}
			cc.LastPromptAt = now
			marshaled, marshalErr := cc.Marshal()
			if marshalErr != nil {
				return fmt.Errorf("marshal context: %w", marshalErr)
			}
			convo.Context = marshaled
			_, err = q.UpsertConversation(ctx, store.UpsertConversationParams{
				UserID:  pgtypeUUID(userID),
				State:   convo.State,
				Context: convo.Context,
			})
			if err != nil {
				return fmt.Errorf("conversation: persist: %w", err)
			}
			if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
				Actor:      userID,
				Action:     "clarify_place",
				EntityType: pgtypeText("conversation"),
				EntityID:   pgtypeText(userID),
				Details:    []byte("{}"),
			}); auditErr != nil {
				return fmt.Errorf("append audit: %w", auditErr)
			}
			return nil
		}

		// Determine next state and reply.
		nextState = state
		replyText = ""

		// From error state, next message starts fresh.
		if state == StateError {
			state = StateIdle
			cc = ConversationContext{}
		}

		// Handle confirm from awaiting_confirmation: this is the ONLY path
		// that leads to booking. An explicit "haan" is required.
		if state == StateAwaitingConfirmation && intent.Action == llm.ActionConfirm && replyText == "" {
			// The request ID must exist before the safety check. If it was
			// lost, generate one; never skip recording.
			if cc.RequestID == "" {
				cc.RequestID = newRequestID()
			}
			if err := recordBookingRequest(ctx, q, userID, cc.RequestID, now); err != nil {
				return fmt.Errorf("record booking request: %w", err)
			}

			// Safety re-check at booking time.
			// Look up the latest approval for this user.
			var approval *Approval
			row, err := q.GetLatestApprovalByUser(ctx, pgtypeUUID(userID))
			// If no approval found, row is zero value and err is non-nil;
			// the subsequent check handles this gracefully.
			_ = err
			if err == nil && row.Status == "approved" {
				a := &Approval{
					ID:        uuidToString(row.ID),
					UserID:    uuidToString(row.UserID),
					ChildID:   uuidToString(row.ChildID),
					Reason:    row.Reason,
					Status:    row.Status,
					ShortCode: row.ShortCode,
					ExpiresAt: row.ExpiresAt.Time,
				}
				var snapshot map[string]any
				if err := json.Unmarshal(row.OrderSnapshot, &snapshot); err == nil {
					if v, ok := snapshot["pickup"].(string); ok {
						a.Pickup = v
					}
					if v, ok := snapshot["drop"].(string); ok {
						a.Drop = v
					}
					if v, ok := snapshot["request_id"].(string); ok {
						a.RequestID = v
					}
				}
				approval = a
			}

			decision := e.safety.Check(ctx, safety.SafetyRequest{
				UserID:       userID,
				Pickup:       cc.Pickup,
				Drop:         cc.Drop,
				IsSavedPlace: cc.DropPlaceID != "",
				FarePaise:    cc.FarePaise,
				Now:          now,
				RequestID:    cc.RequestID,
				Approval:     approval,
			})

			switch decision.Type {
			case safety.SafetyDeny:
				nextState = StateIdle
				replyText = replies.RenderSafetyDeny(lang, decision.Reason)
				cc.RequestID = ""
				if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
					Actor:      userID,
					Action:     "safety_deny_at_booking",
					EntityType: pgtypeText("conversation"),
					EntityID:   pgtypeText(userID),
					Details:    []byte(`{"reason":"` + decision.Reason + `"}`),
				}); auditErr != nil {
					return fmt.Errorf("append audit: %w", auditErr)
				}
			case safety.SafetyNeedsApproval:
				// At booking time, NeedsApproval is treated as deny.
				// The approval was already obtained; if conditions changed,
				// the booking is denied.
				nextState = StateIdle
				replyText = replies.RenderSafetyDeny(lang, decision.Reason)
				cc.RequestID = ""
				if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
					Actor:      userID,
					Action:     "safety_deny_at_booking",
					EntityType: pgtypeText("conversation"),
					EntityID:   pgtypeText(userID),
					Details:    []byte(`{"reason":"` + decision.Reason + `"}`),
				}); auditErr != nil {
					return fmt.Errorf("append audit: %w", auditErr)
				}
			default:
				// Allow: proceed to booking.
				// Generate request ID if not already set.
				if cc.RequestID == "" {
					cc.RequestID = newRequestID()
				}
				idempotencyKey := "booking:" + cc.RequestID

				// Create order (confirmed) in this transaction.
				order, dbErr := q.CreateOrder(ctx, store.CreateOrderParams{
					UserID:         pgtypeUUID(userID),
					Type:           "ride",
					Status:         "confirmed",
					Pickup:         pgtypeText(cc.Pickup),
					DropLocation:   pgtypeText(cc.Drop),
					AmountPaise:    cc.FarePaise,
					IdempotencyKey: idempotencyKey,
				})
				if dbErr != nil && !errors.Is(dbErr, store.ErrDuplicate) {
					nextState = StateError
					replyText = replies.RenderBookingFailed(lang)
					cc.RequestID = ""
				} else if errors.Is(dbErr, store.ErrDuplicate) {
					// Already booked for this request. Look up the existing order
					// and respond from its real status.
					existingOrder, lookupErr := q.GetOrderByUserAndIdempotencyKey(ctx, store.GetOrderByUserAndIdempotencyKeyParams{
						UserID:         pgtypeUUID(userID),
						IdempotencyKey: idempotencyKey,
					})
					if lookupErr == nil {
						switch existingOrder.Status {
						case "booked", "completed":
							nextState = StateActiveRide
							replyText = replies.RenderAlreadyBooked(lang)
						case "failed":
							nextState = StateError
							replyText = replies.RenderBookingFailed(lang)
						default:
							nextState = StateBooking
							replyText = replies.RenderBookingInProgress(lang)
						}
					} else {
						nextState = StateError
						replyText = replies.RenderBookingFailed(lang)
					}
					cc.RequestID = ""
				} else {
					// Order created. Append audit row in the same transaction.
					details, marshalErr := json.Marshal(map[string]any{
						"order_id":   uuidToString(order.ID),
						"request_id": cc.RequestID,
					})
					if marshalErr != nil {
						slog.Warn("marshal details failed", "error", marshalErr)
					}
					_, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
						Actor:      userID,
						Action:     "order_created",
						EntityType: pgtypeText("order"),
						EntityID:   pgtypeText(uuidToString(order.ID)),
						Details:    details,
					})
					if auditErr != nil {
						return fmt.Errorf("append audit: %w", auditErr)
					}
					nextState = StateBooking
					needsBooking = true
					replyText = "" // will be set after booking
				}
			}
		}

		// Handle decline from awaiting_confirmation.
		if state == StateAwaitingConfirmation && intent.Action == llm.ActionDecline {
			nextState = StateCancelled
			replyText = replies.RenderCancelled(lang)
			cc = ConversationContext{}
		}

		// Handle cancel. Only a plain reset in idle, awaiting_pickup,
		// awaiting_drop and awaiting_confirmation. In booking and
		// active_ride, cancel does NOT reset the conversation.
		if intent.Action == llm.ActionCancel {
			if state == StateBooking || state == StateActiveRide {
				// Do not reset. Reply honestly.
				if state == StateBooking {
					replyText = replies.RenderCancelDuringBooking(lang)
				} else {
					replyText = replies.RenderCancelDuringRide(lang)
				}
				nextState = state
				// Append audit row.
				auditAction := "cancel_requested_during_booking"
				if state == StateActiveRide {
					auditAction = "cancel_requested_during_active_ride"
				}
				if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
					Actor:      userID,
					Action:     auditAction,
					EntityType: pgtypeText("conversation"),
					EntityID:   pgtypeText(userID),
					Details:    []byte("{}"),
				}); auditErr != nil {
					return fmt.Errorf("append audit: %w", auditErr)
				}
				// Only call Booker.Cancel from active_ride.
				if state == StateActiveRide && e.booker != nil {
					if err := e.booker.Cancel(ctx, ""); err != nil {
						slog.Error("booker cancel failed", "error", err, "user_id", userID)
					}
				}
			} else {
				nextState = StateCancelled
				replyText = replies.RenderCancelled(lang)
				cc = ConversationContext{}
				cc.RequestID = ""
			}
		}

		// "haan" while booking and active_ride is handled by the one-active-ride
		// guard above.

		// Handle timeout: if the conversation was reset due to idle timeout,
		// a late "haan" (or any confirm with nothing pending) gets a timeout reply.
		if cc.TimedOut && intent.Action == llm.ActionConfirm && replyText == "" {
			nextState = StateIdle
			replyText = replies.RenderTimeout(lang)
			cc.TimedOut = false
		}

		// Handle confirm with nothing pending.
		if intent.Action == llm.ActionConfirm && state != StateAwaitingConfirmation && state != StateAwaitingApproval && state != StateActiveRide && state != StateBooking && replyText == "" {
			nextState = state
			replyText = replies.RenderNoPendingBooking(lang)
		}

		// Handle help.
		if intent.Action == llm.ActionHelp && state != StateAwaitingApproval {
			nextState = state
			replyText = replies.RenderHelp(lang)
		}

		// Handle unknown.
		if intent.Action == llm.ActionUnknown && replyText == "" && state != StateAwaitingApproval {
			nextState = state
			replyText = replies.RenderUnknown(lang)
		}

		// Active ride check already handled above (before place resolution).

		// Handle awaiting_approval state. A book-ride message is a correction,
		// handled below, not a "still waiting" message.
		if state == StateAwaitingApproval && intent.Action != llm.ActionBookRide {
			// Cancel cancels the pending approval.
			if intent.Action == llm.ActionCancel {
				// Void the pending approval.
				row, err := q.GetLatestApprovalByUser(ctx, pgtypeUUID(userID))
				if err == nil && row.Status == "pending" {
					if _, updateErr := q.UpdateApprovalStatus(ctx, store.UpdateApprovalStatusParams{
						ID:     row.ID,
						Status: "denied",
					}); updateErr != nil {
						slog.Warn("approval update failed", "error", updateErr)
					}
				}
				nextState = StateIdle
				replyText = replies.RenderCancelled(lang)
				cc = ConversationContext{}
				cc.RequestID = ""
			} else {
				// Any other message: still waiting.
				nextState = StateAwaitingApproval
				replyText = replies.RenderApprovalNeeded(lang)
				// Check expiry (15 minutes).
				if now.Sub(cc.LastPromptAt) > 15*time.Minute {
					nextState = StateIdle
					replyText = replies.RenderTimeout(lang)
					cc = ConversationContext{}
					cc.RequestID = ""
					if e.notifier != nil {
						if notifyErr := e.notifier.Notify(ctx, userID, "Approval expired. Please try again."); notifyErr != nil {
							slog.Warn("notifier failed", "error", notifyErr)
						}
					}
				}
			}
		}

		// Correction in awaiting_approval or awaiting_confirmation: a message
		// naming a place changes the request. The old approval is voided and
		// safety runs again on the new request.
		if (state == StateAwaitingApproval || state == StateAwaitingConfirmation) && intent.Action == llm.ActionBookRide {
			if err := e.voidOpenApprovals(ctx, q, userID); err != nil {
				return err
			}
			// Keep cc.RequestID: a correction is the same request, not a new
			// one. Only the approval is voided.

			changeText := correctionChangeText(intent)
			nextState, replyText = e.handleBookRideIntent(StateIdle, intent, cc, lang)
			if nextState == StateAwaitingConfirmation {
				var evalErr error
				nextState, replyText, evalErr = e.evaluateBookingSafety(ctx, q, userID, &cc, lang, now)
				if evalErr != nil {
					return evalErr
				}
			}
			replyText = changeText + replyText
		}

		// Handle book_ride intent (collecting places).
		if intent.Action == llm.ActionBookRide && replyText == "" {
			// A new booking from an active or terminal state starts fresh.
			if state == StateActiveRide || state == StateCompleted || state == StateCancelled || state == StateError {
				oldPickup := cc.Pickup
				oldDrop := cc.Drop
				cc = ConversationContext{}
				cc.Pickup = oldPickup
				cc.Drop = oldDrop
				state = StateIdle
			}
			ns, rt := e.handleBookRideIntent(state, intent, cc, lang)
			nextState = ns
			replyText = rt

			// Safety check when request becomes complete (both places resolved).
			// This runs BEFORE showing the confirmation message.
			if nextState == StateAwaitingConfirmation {
				var evalErr error
				nextState, replyText, evalErr = e.evaluateBookingSafety(ctx, q, userID, &cc, lang, now)
				if evalErr != nil {
					return evalErr
				}
			}

		}
		// Clear request ID on terminal/reset paths.
		if nextState == StateCancelled || nextState == StateError || nextState == StateCompleted {
			cc.RequestID = ""
		}
		if nextState == StateIdle {
			cc.RequestID = ""
		}

		convo.State = string(nextState)
		cc.LastPromptAt = now
		cc.TimedOut = false
		marshaled, marshalErr := cc.Marshal()
		if marshalErr != nil {
			return fmt.Errorf("marshal context: %w", marshalErr)
		}
		convo.Context = marshaled

		_, err = q.UpsertConversation(ctx, store.UpsertConversationParams{
			UserID:  pgtypeUUID(userID),
			State:   convo.State,
			Context: convo.Context,
		})
		if err != nil {
			return fmt.Errorf("conversation: persist: %w", err)
		}

		details, marshalErr := json.Marshal(map[string]any{
			"intent": string(intent.Action),
			"state":  nextState,
		})
		if marshalErr != nil {
			return fmt.Errorf("marshal details: %w", marshalErr)
		}
		if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
			Actor:      userID,
			Action:     "message_handled",
			EntityType: pgtypeText("conversation"),
			EntityID:   pgtypeText(userID),
			Details:    details,
		}); auditErr != nil {
			return fmt.Errorf("append audit: %w", auditErr)
		}

		reply = Reply{Text: replyText}
		return nil
	})

	if err != nil {
		if errors.Is(err, errTurnAlreadyClaimed) {
			turn, loadErr := e.store.Queries().GetConversationTurn(ctx, messageID)
			if loadErr != nil {
				return Reply{}, fmt.Errorf("conversation: load claimed turn: %w", loadErr)
			}
			return Reply{Text: turn.ReplyText}, nil
		}
		return Reply{}, err
	}

	// Phase 2: booking (outside transaction).
	if needsBooking {
		idempotencyKey := "booking:" + cc.RequestID

		// Call Booker with timeout.
		bookCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		result, err := e.booker.Book(bookCtx, BookingRequest{
			UserID:         userID,
			Pickup:         cc.Pickup,
			Drop:           cc.Drop,
			IdempotencyKey: idempotencyKey,
		})

		if err != nil {
			// Determine if this is a definite rejection or ambiguous.
			isRejected := errors.Is(err, ErrBookingRejected)

			if isRejected {
				// Definite failure: mark order as failed.
				err2 := e.store.WithTx(ctx, func(q *store.Queries) error {
					order, err := q.GetOrderByUserAndIdempotencyKey(ctx, store.GetOrderByUserAndIdempotencyKeyParams{
						UserID:         pgtypeUUID(userID),
						IdempotencyKey: idempotencyKey,
					})
					if err != nil {
						return err
					}
					if err := q.UpdateOrderStatus(ctx, store.UpdateOrderStatusParams{
						ID:     order.ID,
						Status: "failed",
					}); err != nil {
						return err
					}
					_, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
						Actor:      userID,
						Action:     "booking_failed",
						EntityType: pgtypeText("order"),
						EntityID:   pgtypeText(uuidToString(order.ID)),
						Details:    []byte("{}"),
					})
					if auditErr != nil {
						return fmt.Errorf("append audit: %w", auditErr)
					}
					// Update conversation state to error.
					convo, err := q.GetConversationForUpdate(ctx, pgtypeUUID(userID))
					if err != nil {
						return err
					}
					convo.State = string(StateError)
					cc.RequestID = ""
					marshaled, marshalErr := cc.Marshal()
					if marshalErr != nil {
						return fmt.Errorf("marshal context: %w", marshalErr)
					}
					convo.Context = marshaled
					_, err = q.UpsertConversation(ctx, store.UpsertConversationParams{
						UserID:  pgtypeUUID(userID),
						State:   convo.State,
						Context: convo.Context,
					})
					return err
				})
				if err2 != nil {
					// Log but don't fail the request.
					slog.Error("mark failed transaction", "error", err2, "user_id", userID)
				}
				reply = Reply{Text: replies.RenderBookingFailed(lang)}
			} else {
				// Ambiguous (timeout, network, unknown): order stays confirmed.
				// Audit "booking_outcome_unknown".
				err2 := e.store.WithTx(ctx, func(q *store.Queries) error {
					order, err := q.GetOrderByUserAndIdempotencyKey(ctx, store.GetOrderByUserAndIdempotencyKeyParams{
						UserID:         pgtypeUUID(userID),
						IdempotencyKey: idempotencyKey,
					})
					if err != nil {
						return err
					}
					_, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
						Actor:      userID,
						Action:     "booking_outcome_unknown",
						EntityType: pgtypeText("order"),
						EntityID:   pgtypeText(uuidToString(order.ID)),
						Details:    []byte("{}"),
					})
					if auditErr != nil {
						return fmt.Errorf("append audit: %w", auditErr)
					}
					// State stays booking.
					return nil
				})
				if err2 != nil {
					slog.Error("audit unknown outcome", "error", err2, "user_id", userID)
				}
				reply = Reply{Text: replies.RenderBookingBeingChecked(lang)}
			}
		} else {
			// Success: update order to booked with retries.
			bookingDeepLink = result.DeepLink
			var updateErr error
			for attempt := 0; attempt < 3; attempt++ {
				if attempt > 0 {
					time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
				}
				updateErr = e.store.WithTx(ctx, func(q *store.Queries) error {
					order, err := q.GetOrderByUserAndIdempotencyKey(ctx, store.GetOrderByUserAndIdempotencyKeyParams{
						UserID:         pgtypeUUID(userID),
						IdempotencyKey: idempotencyKey,
					})
					if err != nil {
						return err
					}
					if err := q.UpdateOrderStatus(ctx, store.UpdateOrderStatusParams{
						ID:     order.ID,
						Status: "booked",
					}); err != nil {
						return err
					}
					_, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
						Actor:      userID,
						Action:     "booking_succeeded",
						EntityType: pgtypeText("order"),
						EntityID:   pgtypeText(uuidToString(order.ID)),
						Details:    []byte("{}"),
					})
					if auditErr != nil {
						return fmt.Errorf("append audit: %w", auditErr)
					}
					// Update conversation state to active_ride.
					convo, err := q.GetConversationForUpdate(ctx, pgtypeUUID(userID))
					if err != nil {
						return err
					}
					convo.State = string(StateActiveRide)
					cc.RequestID = ""
					marshaled, marshalErr := cc.Marshal()
					if marshalErr != nil {
						return fmt.Errorf("marshal context: %w", marshalErr)
					}
					convo.Context = marshaled
					_, err = q.UpsertConversation(ctx, store.UpsertConversationParams{
						UserID:  pgtypeUUID(userID),
						State:   convo.State,
						Context: convo.Context,
					})
					return err
				})
				if updateErr == nil {
					break
				}
			}
			if updateErr != nil {
				// Failed after retries: log at error level, leave order confirmed.
				slog.Error("mark booked failed after retries", "error", updateErr, "user_id", userID)
				// Add booking timeout check later.
			}
			reply = Reply{Text: replies.RenderBooked(lang, bookingDeepLink)}
		}
	}

	if reply.Text == "" {
		reply.Text = replyText
	}

	if messageID != "" {
		rows, err := e.store.Queries().SetConversationTurnReply(ctx, store.SetConversationTurnReplyParams{
			MessageID: messageID,
			ReplyText: reply.Text,
		})
		if err != nil {
			return Reply{}, fmt.Errorf("conversation: store final turn reply: %w", err)
		}
		if rows != 1 {
			return Reply{}, fmt.Errorf("conversation: store final turn reply: %d rows", rows)
		}
	}

	return reply, nil
}

func (e *Engine) handleBookRideIntent(state State, intent llm.Intent, cc ConversationContext, lang replies.Language) (State, string) {
	switch state {
	case StateIdle, StateAwaitingPickup, StateAwaitingDrop:
		if cc.Pickup != "" && cc.Drop != "" {
			return StateAwaitingConfirmation, replies.RenderConfirm(lang, cc.Pickup, cc.Drop, cc.FarePaise)
		}
		if cc.Pickup != "" {
			return StateAwaitingDrop, replies.RenderAskDrop(lang)
		}
		return StateAwaitingPickup, replies.RenderAskPickup(lang)
	case StateAwaitingConfirmation:
		if cc.Pickup != "" && cc.Drop != "" {
			return StateAwaitingConfirmation, replies.RenderConfirm(lang, cc.Pickup, cc.Drop, cc.FarePaise)
		}
		return StateAwaitingConfirmation, replies.RenderUnknown(lang)
	default:
		return state, replies.RenderUnknown(lang)
	}
}

// evaluateBookingSafety runs the safety check for a complete request. It may
// create an approval row and notify the child. It returns the next state and
// reply text.
func (e *Engine) evaluateBookingSafety(ctx context.Context, q *store.Queries, userID string, cc *ConversationContext, lang replies.Language, now time.Time) (State, string, error) {
	if cc.RequestID == "" {
		cc.RequestID = newRequestID()
	}
	if err := recordBookingRequest(ctx, q, userID, cc.RequestID, now); err != nil {
		return StateError, replies.RenderBookingFailed(lang), fmt.Errorf("record booking request: %w", err)
	}

	decision := e.safety.Check(ctx, safety.SafetyRequest{
		UserID:       userID,
		Pickup:       cc.Pickup,
		Drop:         cc.Drop,
		IsSavedPlace: cc.DropPlaceID != "",
		FarePaise:    cc.FarePaise,
		Now:          now,
		RequestID:    cc.RequestID,
	})

	switch decision.Type {
	case safety.SafetyDeny:
		cc.RequestID = ""
		details, marshalErr := json.Marshal(map[string]any{"reason": decision.Reason})
		if marshalErr != nil {
			return StateIdle, "", fmt.Errorf("marshal audit: %w", marshalErr)
		}
		if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
			Actor:      userID,
			Action:     "safety_deny",
			EntityType: pgtypeText("conversation"),
			EntityID:   pgtypeText(userID),
			Details:    details,
		}); auditErr != nil {
			return StateIdle, "", fmt.Errorf("append audit: %w", auditErr)
		}
		return StateIdle, replies.RenderSafetyDeny(lang, decision.Reason), nil

	case safety.SafetyNeedsApproval:
		childID := ActiveFamilyChild(ctx, q, userID)
		if childID == "" {
			cc.RequestID = ""
			return StateError, replies.RenderSafetyDeny(lang, "no_approver"), nil
		}

		snapshot, marshalErr := json.Marshal(map[string]any{
			"pickup":     cc.Pickup,
			"drop":       cc.Drop,
			"request_id": cc.RequestID,
		})
		if marshalErr != nil {
			return StateError, replies.RenderBookingFailed(lang), fmt.Errorf("marshal snapshot: %w", marshalErr)
		}

		// Uppercase so the code in the message, the stored row and the
		// parsed child reply all agree byte for byte. The parser normalises
		// typed input to upper case, so a lowercase stored code could never
		// be approved.
		shortCode := strings.ToUpper(newRequestID()[:6])
		expiresAt := now.Add(15 * time.Minute)
		created, err := q.CreateApproval(ctx, store.CreateApprovalParams{
			UserID:        pgtypeUUID(userID),
			ChildID:       pgtypeUUID(childID),
			OrderSnapshot: snapshot,
			Reason:        decision.Reason,
			ShortCode:     shortCode,
			CreatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
			ExpiresAt:     pgtype.Timestamptz{Time: expiresAt, Valid: true},
		})
		if err != nil {
			cc.RequestID = ""
			return StateError, replies.RenderBookingFailed(lang), fmt.Errorf("create approval: %w", err)
		}

		if e.notifier != nil {
			if notifyErr := e.notifier.NotifyApproval(ctx, childID, cc.Drop, shortCode); notifyErr != nil {
				// The approval cannot proceed without the child seeing it.
				// Void it in this transaction and return the parent to idle
				// instead of leaving a dead request open for 15 minutes.
				if _, voidErr := q.VoidApproval(ctx, created.ID); voidErr != nil {
					return StateError, replies.RenderBookingFailed(lang), fmt.Errorf("void unreachable approval: %w", voidErr)
				}
				if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
					Actor:      userID,
					Action:     "approval_notify_failed",
					EntityType: pgtypeText("approval"),
					EntityID:   pgtypeText(uuidToString(created.ID)),
					Details:    []byte("{}"),
				}); auditErr != nil {
					return StateError, replies.RenderBookingFailed(lang), fmt.Errorf("append approval notify audit: %w", auditErr)
				}
				cc.RequestID = ""
				// The parent is still present in this turn, so this reply is
				// inside their own 24-hour window.
				return StateIdle, replies.RenderFamilyUnreachable(lang), nil
			}
		}

		details, marshalErr := json.Marshal(map[string]any{
			"reason": decision.Reason,
			"code":   shortCode,
		})
		if marshalErr != nil {
			return StateAwaitingApproval, "", fmt.Errorf("marshal audit: %w", marshalErr)
		}
		if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
			Actor:      userID,
			Action:     "safety_needs_approval",
			EntityType: pgtypeText("conversation"),
			EntityID:   pgtypeText(userID),
			Details:    details,
		}); auditErr != nil {
			return StateAwaitingApproval, "", fmt.Errorf("append audit: %w", auditErr)
		}
		return StateAwaitingApproval, replies.RenderApprovalNeeded(lang), nil

	default:
		return StateAwaitingConfirmation, replies.RenderConfirm(lang, cc.Pickup, cc.Drop, cc.FarePaise), nil
	}
}

// voidOpenApprovals voids every pending or approved approval for the user.
func (e *Engine) voidOpenApprovals(ctx context.Context, q *store.Queries, userID string) error {
	approvals, err := q.ListOpenApprovalsForUser(ctx, pgtypeUUID(userID))
	if err != nil {
		return fmt.Errorf("list open approvals: %w", err)
	}
	for _, approval := range approvals {
		rows, err := q.VoidApproval(ctx, approval.ID)
		if err != nil {
			return fmt.Errorf("void approval: %w", err)
		}
		if rows == 0 {
			return fmt.Errorf("void approval: no open approval")
		}
		if e.notifier != nil && approval.ChildID.Valid {
			if notifyErr := e.notifier.Notify(ctx, uuidToString(approval.ChildID), "Earlier request cancelled by parent."); notifyErr != nil {
				slog.Warn("notifier failed", "error", notifyErr)
			}
		}
	}
	return nil
}

// correctionChangeText describes what the parent changed.
func correctionChangeText(intent llm.Intent) string {
	switch {
	case intent.Pickup != "" && intent.Drop != "":
		return "Updated pickup and drop. "
	case intent.Pickup != "":
		return "Updated pickup. "
	case intent.Drop != "":
		return "Updated drop. "
	default:
		return "Updated request. "
	}
}

// isCommand reports whether a string is a command word that should never be
// stored as a place name.
func isCommand(s string) bool {
	s = strings.TrimSpace(strings.ToLower(s))
	switch s {
	case "haan", "yes", "nahi", "no", "cancel", "help", "madad", "ok", "okay":
		return true
	}
	return false
}

// looksLikeAddress reports whether a string looks like an address rather than
// a vague place name. Three or more words, or any digit, qualifies.
func looksLikeAddress(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	// Contains a digit.
	for _, r := range s {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	// Three or more words.
	words := strings.Fields(s)
	return len(words) >= 3
}

func isValidIntent(intent llm.Intent) bool {
	switch intent.Action {
	case llm.ActionBookRide, llm.ActionCancel, llm.ActionConfirm,
		llm.ActionDecline, llm.ActionHelp, llm.ActionUnknown:
	default:
		return false
	}
	if intent.Confidence < 0 || intent.Confidence > 1 {
		return false
	}
	return true
}

func (e *Engine) persist(ctx context.Context, q *store.Queries, userID string, convo store.Conversation, cc ConversationContext, action string, intent llm.Intent, state State) error {
	convo.State = string(state)
	cc.LastPromptAt = e.clock.Now()
	marshaled, marshalErr := cc.Marshal()
	if marshalErr != nil {
		return fmt.Errorf("marshal context: %w", marshalErr)
	}
	convo.Context = marshaled
	_, err := q.UpsertConversation(ctx, store.UpsertConversationParams{
		UserID:  pgtypeUUID(userID),
		State:   convo.State,
		Context: convo.Context,
	})
	if err != nil {
		return fmt.Errorf("conversation: persist: %w", err)
	}
	details, marshalErr := json.Marshal(map[string]any{
		"intent": string(intent.Action),
		"state":  state,
	})
	if marshalErr != nil {
		slog.Warn("marshal details failed", "error", marshalErr)
	}
	if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
		Actor:      userID,
		Action:     action,
		EntityType: pgtypeText("conversation"),
		EntityID:   pgtypeText(userID),
		Details:    details,
	}); auditErr != nil {
		return fmt.Errorf("append audit: %w", auditErr)
	}
	return nil
}
