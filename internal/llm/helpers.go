package llm

import "strings"

func containsAny(text string, keywords ...string) bool {
	for _, kw := range keywords {
		if strings.Contains(text, kw) {
			return true
		}
	}
	return false
}

func extractPlaces(text string) (pickup, drop string) {
	lower := strings.ToLower(text)
	// Pattern: "X se Y" or "X se Y jaana"
	if idx := strings.Index(lower, " se "); idx >= 0 {
		pickup = strings.TrimSpace(text[:idx])
		rest := strings.TrimSpace(text[idx+4:])
		// Remove trailing verbs
		lowerRest := strings.ToLower(rest)
		for _, verb := range []string{"jaana hai", "jaana", "aana hai", "aana", "chahiye", "book karo", "book"} {
			if strings.HasSuffix(lowerRest, verb) {
				rest = strings.TrimSpace(rest[:len(rest)-len(verb)])
				lowerRest = strings.ToLower(rest)
			}
		}
		if rest != "" {
			drop = rest
		}
	} else if strings.HasSuffix(lower, " se") {
		pickup = strings.TrimSpace(text[:len(text)-3])
	}

	// Pattern: "from X to Y"
	if pickup == "" && drop == "" {
		if idx := strings.Index(lower, " from "); idx >= 0 {
			rest := text[idx+6:]
			lowerRest := strings.ToLower(rest)
			if toIdx := strings.Index(lowerRest, " to "); toIdx >= 0 {
				pickup = strings.TrimSpace(rest[:toIdx])
				drop = strings.TrimSpace(rest[toIdx+4:])
			}
		}
	}

	// Pattern: "pickup X, drop Y"
	if pickup == "" && drop == "" {
		if idx := strings.Index(lower, "pickup "); idx >= 0 {
			rest := text[idx+7:]
			if commaIdx := strings.Index(rest, ","); commaIdx >= 0 {
				pickup = strings.TrimSpace(rest[:commaIdx])
				dropPart := strings.TrimSpace(rest[commaIdx+1:])
				dropPartLower := strings.ToLower(dropPart)
				dropPart = strings.TrimPrefix(dropPart, "drop ")
				_ = dropPartLower
				drop = strings.TrimSpace(dropPart)
			}
		}
	}

	return pickup, drop
}

// looksLikePlaceName reports whether text is likely a place name rather than
// a command or an unknown phrase.
func looksLikePlaceName(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, r := range lower {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	keywords := []string{
		"ghar", "mandir", "hospital", "office", "station", "airport",
		"market", "road", "marg", "nagar", "colony", "sector", "park",
		"temple", "home", "school", "college", "chowk", "gate", "bagh",
		"vihar", "puram", "enclave", "layout", "cross", "extension",
	}
	if containsAny(lower, keywords...) {
		return true
	}
	return len(strings.Fields(lower)) >= 3
}
