package conversation

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseApprovalCommand(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		code    string
		approve bool
		ok      bool
	}{
		{name: "approve", text: "APPROVE A1B2C3", code: "A1B2C3", approve: true, ok: true},
		{name: "deny lower case", text: " deny a1b2c3 ", code: "A1B2C3", approve: false, ok: true},
		{name: "mixed case", text: "ApPrOvE AbC123", code: "ABC123", approve: true, ok: true},
		{name: "missing code", text: "APPROVE", ok: false},
		{name: "extra words", text: "please APPROVE A1B2C3", ok: false},
		{name: "trailing words", text: "APPROVE A1B2C3 now", ok: false},
		{name: "symbol code", text: "APPROVE A1-B2-C3", ok: false},
		{name: "short code", text: "APPROVE ABC", ok: false},
		{name: "question", text: "kya main approve karun?", ok: false},
		{name: "empty", text: "   ", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, approve, ok := ParseApprovalCommand(tc.text)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.code, code)
			require.Equal(t, tc.approve, approve)
		})
	}
}
