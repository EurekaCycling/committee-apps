package mail

import "strings"

// Classify decides where an inbound message lands. Order matters: a virus is
// never released by the allowlist, and the allowlist overrides spam checks.
func Classify(v Verdicts, mb *Mailbox, sender string) string {
	if verdictFailed(v.Virus) {
		return StatusQuarantine
	}
	if mb != nil && listMatches(mb.Allowlist, sender) {
		return StatusInbox
	}
	if verdictFailed(v.DMARC) {
		policy := strings.ToLower(v.DMARCPolicy)
		if policy == "reject" || policy == "quarantine" {
			return StatusSpam
		}
	}
	if verdictFailed(v.Spam) {
		return StatusSpam
	}
	if mb != nil && listMatches(mb.Blocklist, sender) {
		return StatusSpam
	}
	return StatusInbox
}

func verdictFailed(status string) bool {
	return strings.EqualFold(status, "FAIL")
}
