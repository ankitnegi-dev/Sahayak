package safety

import (
	"context"
	"time"
)

// Clock is an injectable time source.
type Clock interface {
	Now() time.Time
}

// RealClock returns the system time.
type RealClock struct{}

// Now implements Clock.
func (RealClock) Now() time.Time { return time.Now().UTC() }

// Approval is a snapshot of a safety check that required child approval.
// (Moved from conversation package to break import cycle.)
type Approval struct {
	ID        string
	UserID    string
	ChildID   string
	Reason    string
	Status    string
	ShortCode string
	Pickup    string
	Drop      string
	RequestID string
	CreatedAt time.Time
	ExpiresAt time.Time
	DecidedAt *time.Time
}

// SafetyRequest is what the engine sends to a SafetyChecker.
type SafetyRequest struct {
	UserID       string
	Pickup       string
	Drop         string
	IsSavedPlace bool
	FarePaise    int64
	Now          time.Time
	RequestID    string
	Approval     *Approval
}

// SafetyDecision is the result of a safety check.
type SafetyDecision struct {
	Type   SafetyDecisionType
	Reason string
}

type SafetyDecisionType string

const (
	SafetyAllow         SafetyDecisionType = "allow"
	SafetyDeny          SafetyDecisionType = "deny"
	SafetyNeedsApproval SafetyDecisionType = "needs_approval"
)

// SafetyChecker decides whether a booking is allowed.
type SafetyChecker interface {
	Check(ctx context.Context, req SafetyRequest) SafetyDecision
}
