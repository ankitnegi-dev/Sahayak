package jobs

import (
	"regexp"
	"strings"
)

const maxStoredErrorLen = 500

// phoneNumber matches an international phone number with or without a leading
// plus. Error strings are the only place a full number can reach the database,
// so they are sanitised before storage and logging.
var phoneNumber = regexp.MustCompile(`\+?\d{10,15}`)

// SanitizeError renders an error for storage in message_outbox.last_error or
// worker_jobs.last_error.
//
// Every string in redactions (the message text, for example) is replaced. Any
// remaining phone number is masked. The result is truncated so a provider
// response cannot bloat the row. Callers must never store the raw error.
func SanitizeError(err error, redactions ...string) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	for _, redaction := range redactions {
		if redaction == "" {
			continue
		}
		s = strings.ReplaceAll(s, redaction, "[redacted]")
	}
	s = phoneNumber.ReplaceAllStringFunc(s, maskNumber)
	if len(s) > maxStoredErrorLen {
		s = s[:maxStoredErrorLen]
	}
	return s
}

func maskNumber(number string) string {
	runes := []rune(number)
	if len(runes) <= 4 {
		return "****"
	}
	return string(runes[:2]) + strings.Repeat("*", len(runes)-4) + string(runes[len(runes)-2:])
}
