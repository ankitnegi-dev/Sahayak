// Package identity holds the small contracts shared by sender lookup and the
// worker routing policy. It deliberately has no database dependency so both
// the composition layer and the worker can use the same sentinel.
package identity

import "errors"

// ErrUnknownSender means the verified WhatsApp number has no user row. It is
// not a transient database error: retrying the same lookup cannot succeed.
var ErrUnknownSender = errors.New("identity: unknown sender")
