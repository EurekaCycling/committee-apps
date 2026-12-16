package main

import (
	"strings"
	"testing"

	mmtypes "github.com/aws/aws-sdk-go-v2/service/mailmanager/types"
)

func TestResourceName(t *testing.T) {
	if got := resourceName("vice.president@eurekacycling.org.au"); got != "eureka-vice-president" {
		t.Errorf("resourceName = %q", got)
	}
}

func TestGeneratePassword(t *testing.T) {
	a, err := generatePassword()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := generatePassword()
	if len(a) != 32 || a == b {
		t.Errorf("unexpected passwords %q %q", a, b)
	}
	if strings.Trim(a, passwordAlphabet) != "" {
		t.Errorf("password has characters outside the alphabet: %q", a)
	}
}

func TestSendAsRules(t *testing.T) {
	rules := sendAsRules("info@eurekacycling.org.au", "mail-bucket", "arn:aws:iam::1:role/r")
	if len(rules) != 2 {
		t.Fatalf("rules = %d", len(rules))
	}
	if _, ok := rules[0].Actions[0].(*mmtypes.RuleActionMemberDrop); !ok || len(rules[0].Unless) != 1 {
		t.Error("first rule must drop unless From is the mailbox")
	}
	write, ok := rules[1].Actions[0].(*mmtypes.RuleActionMemberWriteToS3)
	if !ok || *write.Value.S3Prefix != "sent-raw/info@eurekacycling.org.au/" {
		t.Error("second rule must archive under sent-raw/{address}/ before sending")
	}
	if _, ok := rules[1].Actions[1].(*mmtypes.RuleActionMemberSend); !ok {
		t.Error("second rule must send")
	}
}
