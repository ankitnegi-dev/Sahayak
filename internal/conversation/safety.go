package conversation

import (
	"context"

	"github.com/ankitnegi-dev/Sahayak/internal/safety"
)

// PermissiveSafety always allows. Used in tests.
type PermissiveSafety struct{}

// Check implements safety.SafetyChecker.
func (PermissiveSafety) Check(_ context.Context, _ safety.SafetyRequest) safety.SafetyDecision {
	return safety.SafetyDecision{Type: safety.SafetyAllow}
}

// compile-time assertion.
var _ safety.SafetyChecker = PermissiveSafety{}
