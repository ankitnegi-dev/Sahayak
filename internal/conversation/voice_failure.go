package conversation

import (
	"context"
	"errors"
	"fmt"
)

// voiceUnusableMessage is sent to the child. It never contains a transcript or
// any guessed content, only the fact that the voice could not be understood.
const voiceUnusableMessage = "Aapke parent ki voice note 3 baar samajh nahi aayi. Kripya unse baat karein. Koi booking nahi hui."

// NotifyVoiceUnusable tells the parent's active child that three voice notes
// could not be transcribed. It is best-effort from the worker's point of view
// and returns an error when there is no active child to tell.
func (e *Engine) NotifyVoiceUnusable(ctx context.Context, parentID string) error {
	if e.notifier == nil {
		return errors.New("conversation: no notifier configured")
	}
	childID := ActiveFamilyChild(ctx, e.store.Queries(), parentID)
	if childID == "" {
		return errors.New("conversation: parent has no active family child")
	}
	if err := e.notifier.Notify(ctx, childID, voiceUnusableMessage); err != nil {
		return fmt.Errorf("conversation: notify child of unusable voice: %w", err)
	}
	return nil
}
