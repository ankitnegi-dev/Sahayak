package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
)

// Approval is an alias for safety.Approval.
type Approval = safety.Approval

// DecideApproval processes an approval decision from a child.
func (e *Engine) DecideApproval(ctx context.Context, actorUserID, code string, approve bool) (Approval, error) {
	return e.decideApproval(ctx, "", actorUserID, code, approve)
}

// DecideApprovalMessage is DecideApproval for one inbound WhatsApp message.
//
// It records the resulting status against the message ID inside the same
// transaction as the decision. The worker uses that record to replay the
// acknowledgement when a delivery is retried after the decision committed but
// before the reply was sent, so one decision can never be made twice.
func (e *Engine) DecideApprovalMessage(ctx context.Context, messageID, actorUserID, code string, approve bool) (Approval, error) {
	if strings.TrimSpace(messageID) == "" {
		return Approval{}, errors.New("conversation: message id is required")
	}
	return e.decideApproval(ctx, messageID, actorUserID, code, approve)
}

func (e *Engine) decideApproval(ctx context.Context, messageID, actorUserID, code string, approve bool) (Approval, error) {
	var approval Approval
	err := e.store.WithTx(ctx, func(q *store.Queries) error {
		now := e.clock.Now()

		row, err := q.GetApprovalByCode(ctx, code)
		if err != nil {
			return fmt.Errorf("approval not found: %w", err)
		}

		// Check expiry.
		if row.Status == "pending" && row.ExpiresAt.Time.Before(now) {
			// Update in a committed transaction before returning error.
			if txErr := e.store.WithTx(ctx, func(q2 *store.Queries) error {
				rows, err := q2.UpdateApprovalStatus(ctx, store.UpdateApprovalStatusParams{
					ID:     row.ID,
					Status: "expired",
				})
				if err != nil || rows == 0 {
					return fmt.Errorf("update approval expired: %w", err)
				}
				convo, err := q2.GetConversationForUpdate(ctx, row.UserID)
				if err == nil {
					convo.State = string(StateIdle)
					marshaled, marshalErr := (ConversationContext{}).Marshal()
					if marshalErr != nil {
						return fmt.Errorf("marshal context: %w", marshalErr)
					}
					convo.Context = marshaled
					if _, upsertErr := q2.UpsertConversation(ctx, store.UpsertConversationParams{
						UserID:  row.UserID,
						State:   convo.State,
						Context: convo.Context,
					}); upsertErr != nil {
						return fmt.Errorf("update conversation: %w", upsertErr)
					}
				}
				return nil
			}); txErr != nil {
				return fmt.Errorf("update expired approval: %w", txErr)
			}
			if e.notifier != nil {
				if notifyErr := e.notifier.Notify(ctx, uuidToString(row.UserID), "Approval expired. Please try again."); notifyErr != nil {
					slog.Warn("notifier failed", "error", notifyErr)
				}
			}
			return fmt.Errorf("approval expired")
		}

		if row.Status != "pending" {
			return fmt.Errorf("approval already decided: %s", row.Status)
		}

		// Verify the actor is an active family link child of this parent.
		links, err := q.ListFamilyLinks(ctx, store.PgtypeUUID(uuidToString(row.UserID)))
		if err != nil {
			return fmt.Errorf("load family links: %w", err)
		}

		isActiveChild := false
		for _, link := range links {
			if uuidToString(link.ChildID) == actorUserID && link.Status == "active" && uuidToString(link.ParentID) == uuidToString(row.UserID) {
				isActiveChild = true
				break
			}
		}
		if !isActiveChild {
			return fmt.Errorf("actor is not an active family link child of this parent")
		}

		// Decide.
		status := "denied"
		if approve {
			status = "approved"
		}

		// Parse snapshot BEFORE updating conversation state.
		var snapshotPickup, snapshotDrop, snapshotRequestID string
		var snapshot map[string]any
		if err := json.Unmarshal(row.OrderSnapshot, &snapshot); err == nil {
			if v, ok := snapshot["pickup"].(string); ok {
				snapshotPickup = v
			}
			if v, ok := snapshot["drop"].(string); ok {
				snapshotDrop = v
			}
			if v, ok := snapshot["request_id"].(string); ok {
				snapshotRequestID = v
			}
		}

		// Update approval status.
		rows, err := q.UpdateApprovalStatus(ctx, store.UpdateApprovalStatusParams{
			ID:     row.ID,
			Status: status,
		})
		if err != nil {
			return fmt.Errorf("update approval: %w", err)
		}
		if rows == 0 {
			return fmt.Errorf("approval already decided: %s", row.Status)
		}

		// If approved, move the conversation back to awaiting_confirmation.
		if approve {
			convo, err := q.GetConversationForUpdate(ctx, row.UserID)
			if err != nil {
				return fmt.Errorf("load conversation: %w", err)
			}
			convo.State = string(StateAwaitingConfirmation)
			// Update context with the snapshot data.
			cc, unmarshalErr := UnmarshalContext(convo.Context)
			if unmarshalErr != nil {
				return fmt.Errorf("unmarshal context: %w", unmarshalErr)
			}
			cc.RequestID = snapshotRequestID
			if snapshotPickup != "" {
				cc.Pickup = snapshotPickup
			}
			if snapshotDrop != "" {
				cc.Drop = snapshotDrop
			}
			marshaled, marshalErr := cc.Marshal()
			if marshalErr != nil {
				return fmt.Errorf("marshal context: %w", marshalErr)
			}
			convo.Context = marshaled
			_, err = q.UpsertConversation(ctx, store.UpsertConversationParams{
				UserID:  row.UserID,
				State:   convo.State,
				Context: convo.Context,
			})
			if err != nil {
				return fmt.Errorf("update conversation: %w", err)
			}
			// Notify parent with confirmation message.
			if e.notifier != nil {
				msg := "Pickup: " + snapshotPickup + "\nDrop: " + snapshotDrop + "\nKya yeh sahi hai? Haan ya Nahi?"
				if notifyErr := e.notifier.Notify(ctx, uuidToString(row.UserID), msg); notifyErr != nil {
					slog.Warn("notifier failed", "error", notifyErr)
				}
			}
		}

		// If denied, move the conversation back to idle.
		if !approve {
			convo, err := q.GetConversationForUpdate(ctx, row.UserID)
			if err != nil {
				return fmt.Errorf("load conversation: %w", err)
			}
			convo.State = string(StateIdle)
			marshaled2, marshalErr := (ConversationContext{}).Marshal()
			if marshalErr != nil {
				return fmt.Errorf("marshal context: %w", marshalErr)
			}
			convo.Context = marshaled2
			_, err = q.UpsertConversation(ctx, store.UpsertConversationParams{
				UserID:  row.UserID,
				State:   convo.State,
				Context: convo.Context,
			})
			if err != nil {
				return fmt.Errorf("update conversation: %w", err)
			}
			// Notify parent with short message.
			if e.notifier != nil {
				if notifyErr := e.notifier.Notify(ctx, uuidToString(row.UserID), "Booking cancelled by family."); notifyErr != nil {
					slog.Warn("notifier failed", "error", notifyErr)
				}
			}
		}

		// Audit.
		details, marshalErr := json.Marshal(map[string]any{
			"approval_id": uuidToString(row.ID),
			"decided_by":  actorUserID,
			"status":      status,
		})
		if marshalErr != nil {
			return fmt.Errorf("marshal details: %w", marshalErr)
		}
		if _, auditErr := q.AppendAudit(ctx, store.AppendAuditParams{
			Actor:      actorUserID,
			Action:     "approval_decided",
			EntityType: pgtypeText("approval"),
			EntityID:   pgtypeText(uuidToString(row.ID)),
			Details:    details,
		}); auditErr != nil {
			return fmt.Errorf("append audit: %w", auditErr)
		}

		// The marker commits with the decision. If the worker dies before it
		// sends the acknowledgement, the redelivery finds this row and sends
		// the stored outcome instead of deciding a second time.
		if messageID != "" {
			if insertErr := q.InsertApprovalTurn(ctx, store.InsertApprovalTurnParams{
				MessageID: messageID,
				Status:    status,
				CreatedAt: pgtypeTimestamptz(now),
			}); insertErr != nil {
				return fmt.Errorf("record approval turn: %w", insertErr)
			}
		}

		approval = Approval{
			ID:        uuidToString(row.ID),
			UserID:    uuidToString(row.UserID),
			ChildID:   uuidToString(row.ChildID),
			Reason:    row.Reason,
			Status:    status,
			ShortCode: row.ShortCode,
			ExpiresAt: row.ExpiresAt.Time,
		}

		// Set approval fields from parsed snapshot.
		approval.Pickup = snapshotPickup
		approval.Drop = snapshotDrop
		approval.RequestID = snapshotRequestID

		return nil
	})

	return approval, err
}

// ActiveFamilyChild returns the child ID of an active family link for the
// given parent, or empty string if none.
func ActiveFamilyChild(ctx context.Context, q *store.Queries, parentID string) string {
	links, err := q.ListFamilyLinks(ctx, pgtypeUUID(parentID))
	if err != nil {
		return ""
	}
	for _, link := range links {
		if uuidToString(link.ParentID) == parentID && link.Status == "active" {
			return uuidToString(link.ChildID)
		}
	}
	return ""
}
