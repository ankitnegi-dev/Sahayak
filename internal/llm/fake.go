package llm

import (
	"context"
	"strings"
)

// FakeExtractor is a rule-based extractor for tests and for running without an
// API key. It recognises Hindi, Hinglish and English keywords.
//
// It is deliberately simple. It does not understand nuance, and it does not
// need to: the conversation engine handles ambiguity by asking clarifying
// questions, not by guessing.
type FakeExtractor struct{}

// Name returns the extractor name.
func (FakeExtractor) Name() string { return "fake" }

// Extract implements Extractor.
func (FakeExtractor) Extract(_ context.Context, text string, convoContext string) (Intent, error) {
	original := strings.TrimSpace(text)
	lower := strings.ToLower(original)
	if lower == "" {
		return Intent{Action: ActionUnknown, Confidence: 0}, nil
	}
	text = lower

	// The context is passed as a string containing state info.

	// Commands take priority.
	if containsAny(text, "cancel", "ruko", "nahi jaana", "band karo", "mat karo") {
		return Intent{Action: ActionCancel, Confidence: 0.9}, nil
	}
	if text == "haan" || text == "yes" || text == "sahi hai" || text == "theek hai" || text == "ok" || text == "okay" {
		return Intent{Action: ActionConfirm, Confidence: 0.9}, nil
	}
	if text == "nahi" || text == "no" || text == "galat" {
		return Intent{Action: ActionDecline, Confidence: 0.9}, nil
	}
	if containsAny(text, "help", "madad", "kya kar", "kaise") {
		return Intent{Action: ActionHelp, Confidence: 0.9}, nil
	}

	// If the conversation state indicates we're awaiting a place, try to
	// extract places first. If the user provides both, use both. Otherwise
	// treat the whole text as the requested place.
	if strings.Contains(convoContext, "state=awaiting_pickup") {
		p, d := extractPlaces(original)
		if p != "" && d != "" {
			return Intent{Action: ActionBookRide, Pickup: p, Drop: d, Confidence: 0.9}, nil
		}
		if p != "" {
			return Intent{Action: ActionBookRide, Pickup: p, Confidence: 0.9}, nil
		}
		return Intent{Action: ActionBookRide, Pickup: original, Confidence: 0.9}, nil
	}
	if strings.Contains(convoContext, "state=awaiting_drop") {
		_, d := extractPlaces(original)
		if d != "" {
			return Intent{Action: ActionBookRide, Drop: d, Confidence: 0.9}, nil
		}
		return Intent{Action: ActionBookRide, Drop: original, Confidence: 0.9}, nil
	}

	// Corrections while awaiting approval or confirmation: a bare place name
	// is the new drop; "X se" or "X se Y" sets the pickup (and drop).
	if strings.Contains(convoContext, "state=awaiting_approval") || strings.Contains(convoContext, "state=awaiting_confirmation") {
		p, d := extractPlaces(original)
		if p != "" || d != "" {
			return Intent{Action: ActionBookRide, Pickup: p, Drop: d, Confidence: 0.9}, nil
		}
		if looksLikePlaceName(original) {
			return Intent{Action: ActionBookRide, Drop: original, Confidence: 0.9}, nil
		}
		return Intent{Action: ActionUnknown, Confidence: 0.3}, nil
	}

	// Book ride: look for cab/ride keywords.
	if containsAny(text, "cab", "taxi", "ride", "auto", "rickshaw", "book") {
		intent := Intent{Action: ActionBookRide, Confidence: 0.9}
		intent.Pickup, intent.Drop = extractPlaces(original)
		return intent, nil
	}

	// Place names alone might indicate a booking context.
	if containsAny(text, "ghar", "mandir", "hospital", "office", "station", "airport", "market") {
		intent := Intent{Action: ActionBookRide, Confidence: 0.9}
		p, d := extractPlaces(original)
		if p == "" && d == "" {
			// A single place name is a pickup only in idle or awaiting_pickup.
			// Other states handle place names as corrections (drop) above.
			if !strings.Contains(convoContext, "state=idle") && !strings.Contains(convoContext, "state=awaiting_pickup") {
				return Intent{Action: ActionUnknown, Confidence: 0.3}, nil
			}
			intent.Pickup = original
		} else {
			intent.Pickup = p
			intent.Drop = d
		}
		return intent, nil
	}

	return Intent{Action: ActionUnknown, Confidence: 0.3}, nil
}
