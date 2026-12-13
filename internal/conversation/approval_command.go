package conversation

import (
	"regexp"
	"strings"
)

// approvalCommand matches "APPROVE <code>" or "DENY <code>". Parsing is
// deterministic and does not involve the LLM: an approval is a security
// decision, so the only accepted inputs are these two literal verbs.
var approvalCommand = regexp.MustCompile(`(?i)^\s*(approve|deny)\s+([a-z0-9]{4,12})\s*$`)

// ParseApprovalCommand extracts a child's approval decision.
//
// It returns ok=false for anything that is not exactly one of the accepted
// forms. The code is normalised to upper case so a phone keyboard that
// lowercases the input still matches the stored code.
func ParseApprovalCommand(text string) (code string, approve bool, ok bool) {
	match := approvalCommand.FindStringSubmatch(text)
	if match == nil {
		return "", false, false
	}
	return strings.ToUpper(match[2]), strings.EqualFold(match[1], "approve"), true
}
