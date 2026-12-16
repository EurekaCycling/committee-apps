package mail

import (
	"errors"
	"io/fs"
	"os"
	"testing"
)

// The local mailbox config (git-ignored: it holds personal emails), applied
// with `mailadmin config-put`.
const staticMailboxesPath = "../../../infra/mail/mailboxes.json"

func TestStaticMailboxesValid(t *testing.T) {
	data, err := os.ReadFile(staticMailboxesPath)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("no local " + staticMailboxesPath)
	}
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(testDomain); err != nil {
		t.Fatal(err)
	}
	for _, mb := range cfg.Mailboxes {
		if mb.IngressPointID != "" || mb.RuleSetID != "" {
			t.Errorf("%s: ingressPointId and ruleSetId are managed by mailadmin; leave them out", mb.Address)
		}
	}
}
