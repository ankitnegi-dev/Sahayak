package jobs_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ankitnegi-dev/Sahayak/internal/jobs"
)

func TestSanitizeError_RedactsMessageTextAndPhones(t *testing.T) {
	const text = "mere liye cab book karo"
	const phone = "+919812345678"
	raw := errors.New(`send to ` + phone + ` failed for "` + text + `"`)

	got := jobs.SanitizeError(raw, text)

	if strings.Contains(got, text) {
		t.Errorf("sanitised error still contains message text: %q", got)
	}
	if strings.Contains(got, phone) {
		t.Errorf("sanitised error still contains the full phone number: %q", got)
	}
	if strings.Contains(got, "919812345678") {
		t.Errorf("sanitised error still contains the phone digits: %q", got)
	}
	if !strings.Contains(got, "[redacted]") {
		t.Errorf("sanitised error = %q, want [redacted] marker", got)
	}
}

func TestSanitizeError_TruncatesLongErrors(t *testing.T) {
	got := jobs.SanitizeError(errors.New(strings.Repeat("x", 900)))
	if len(got) != 500 {
		t.Errorf("len(SanitizeError(long)) = %d, want 500", len(got))
	}
}

func TestSanitizeError_NilIsEmpty(t *testing.T) {
	if got := jobs.SanitizeError(nil); got != "" {
		t.Errorf("SanitizeError(nil) = %q, want empty", got)
	}
}
