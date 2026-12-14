// Package identity holds the small contracts shared by sender lookup and the
// worker routing policy. It deliberately has no database dependency so both
// the composition layer and the worker can use the same sentinel.
package identity

import (
	"errors"
	"strings"
)

// ErrUnknownSender means the verified WhatsApp number has no user row. It is
// not a transient database error: retrying the same lookup cannot succeed.
var ErrUnknownSender = errors.New("identity: unknown sender")

// CanonicalPhone converts a verified WhatsApp sender ID into the E.164 form
// stored in users.phone.
//
// Meta's webhook sends "919812345678" without a plus, while the seed and the
// Graph API use "+919812345678". Identity must not depend on which of the two
// representations a caller happens to hold, so digits-only input gains the
// plus here. Anything else is returned trimmed but otherwise unchanged, and
// will simply not match.
func CanonicalPhone(raw string) string {
	phone := strings.TrimSpace(raw)
	if phone == "" || strings.HasPrefix(phone, "+") {
		return phone
	}
	for _, r := range phone {
		if r < '0' || r > '9' {
			return phone
		}
	}
	return "+" + phone
}
