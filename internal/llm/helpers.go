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