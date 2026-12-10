// Package app contains the construction shared by the command binaries.
//
// Keeping this here means the API, the worker and the chat REPL all build the
// conversation engine the same way. A change to the extractor, the booking
// provider or the safety policy happens in one place.
package app

import (
	"github.com/ankitnegi-dev/Sahayak/internal/config"
	"github.com/ankitnegi-dev/Sahayak/internal/conversation"
	"github.com/ankitnegi-dev/Sahayak/internal/llm"
	"github.com/ankitnegi-dev/Sahayak/internal/safety"
	"github.com/ankitnegi-dev/Sahayak/internal/store"
)

// EngineDeps are the collaborators NewEngine needs. Tests can replace any of
// them without touching configuration.
type EngineDeps struct {
	Config    config.Config
	Store     *store.Store
	Notifier  conversation.Notifier
	Extractor llm.Extractor
	Booker    conversation.Booker
	Safety    safety.SafetyChecker
	Clock     safety.Clock
}

// NewEngine builds the conversation engine.
//
// Claude is used when an API key is configured. Without a key the rule-based
// FakeExtractor keeps local runs and tests deterministic and free. Real
// booking providers are not part of Phase 7a, so FakeBooker remains.
func NewEngine(deps EngineDeps) *conversation.Engine {
	extractor := deps.Extractor
	if extractor == nil {
		if deps.Config.Secrets.AnthropicAPIKey != "" {
			extractor = llm.NewClaude(llm.ClaudeConfig{APIKey: deps.Config.Secrets.AnthropicAPIKey})
		} else {
			extractor = llm.FakeExtractor{}
		}
	}

	booker := deps.Booker
	if booker == nil {
		booker = &conversation.FakeBooker{}
	}

	checker := deps.Safety
	if checker == nil {
		checker = safety.NewChecker(deps.Store, safety.RealClock{}, safety.DefaultConfig())
	}

	return conversation.NewEngine(deps.Store, extractor, booker, checker, deps.Notifier, deps.Clock)
}
