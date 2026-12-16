package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/mail"
	"strings"
	"testing"
	"time"
)

const testDomain = "eurekacycling.org.au"

const testConfig = `[
  {
    "address": "treasurer@eurekacycling.org.au",
    "displayName": "Eureka Cycling Treasurer",
    "aliases": ["finance@eurekacycling.org.au"],
    "holders": [
      {"sub": "1", "email": "jo@example.com", "forward": true},
      {"sub": "2", "email": "sam@example.com", "forward": false}
    ],
    "allowlist": ["bank.com.au"],
    "blocklist": ["pest@example.net"]
  },
  {
    "address": "info@eurekacycling.org.au",
    "displayName": "Eureka Cycling",
    "holders": [{"email": "jo@example.com", "forward": true}]
  }
]`

func crlf(s string) []byte {
	return []byte(strings.ReplaceAll(s, "\n", "\r\n"))
}

var plainMessage = crlf(`Received: from mx.example.com
DKIM-Signature: v=1; a=rsa-sha256; d=example.com;
	b=abc123
From: "Alex Rider" <alex@example.com>
To: Treasurer@eurekacycling.org.au
Cc: someone@example.org
Subject: =?UTF-8?Q?Membership_fees_=E2=80=93_2027?=
Date: Mon, 26 Oct 2026 09:00:00 +1100
Message-ID: <root-1@example.com>
MIME-Version: 1.0
Content-Type: text/plain; charset=utf-8

Hello treasurer.
`)

var replyWithAttachment = crlf(`From: Treasurer <treasurer@eurekacycling.org.au>
To: alex@example.com
Subject: Re: Membership fees
Date: Mon, 26 Oct 2026 10:00:00 +1100
Message-ID: <reply-2@eurekacycling.org.au>
In-Reply-To: <root-1@example.com>
References: <root-1@example.com>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="b1"

--b1
Content-Type: multipart/alternative; boundary="b2"

--b2
Content-Type: text/plain; charset=utf-8

Invoice attached.
--b2
Content-Type: text/html; charset=utf-8

<p>Invoice attached.</p>
--b2--
--b1
Content-Type: application/pdf; name="invoice.pdf"
Content-Disposition: attachment; filename="../invoice.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQK
--b1--
`)

func newTestIngester(t *testing.T) (*Ingester, *memStore, *fakeSender) {
	t.Helper()
	mailStore := newMemStore()
	dataStore := newMemStore()
	if err := dataStore.Put(context.Background(), ConfigPath, []byte(testConfig), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{}
	return &Ingester{
		Mail:        mailStore,
		Data:        dataStore,
		Sender:      sender,
		Domain:      testDomain,
		ForwardFrom: "forwarder@" + testDomain,
		AppURL:      "https://committee.example",
	}, mailStore, sender
}

func passVerdicts() Verdicts {
	return Verdicts{Spam: "PASS", Virus: "PASS", SPF: "PASS", DKIM: "PASS", DMARC: "PASS"}
}

func putRaw(t *testing.T, store *memStore, key string, raw []byte) {
	t.Helper()
	if err := store.Put(context.Background(), key, raw, PutOptions{}); err != nil {
		t.Fatal(err)
	}
}

func loadThread(t *testing.T, store *memStore, mailbox, rootID string) Thread {
	t.Helper()
	obj, err := store.Get(context.Background(), threadKey(mailbox, HashID(rootID)))
	if err != nil {
		t.Fatalf("thread not found: %v", err)
	}
	var thread Thread
	if err := json.Unmarshal(obj.Data, &thread); err != nil {
		t.Fatal(err)
	}
	return thread
}

func TestParse(t *testing.T) {
	p, err := Parse(replyWithAttachment)
	if err != nil {
		t.Fatal(err)
	}
	if p.FromAddress() != "treasurer@eurekacycling.org.au" {
		t.Errorf("from = %q", p.FromAddress())
	}
	if p.ThreadRoot() != "<root-1@example.com>" {
		t.Errorf("thread root = %q", p.ThreadRoot())
	}
	if len(p.Attachments) != 1 {
		t.Fatalf("attachments = %d, want 1", len(p.Attachments))
	}
	att := p.Attachments[0]
	if att.Name != "../invoice.pdf" || att.ContentType != "application/pdf" || string(att.Data) != "%PDF-1.4\n" {
		t.Errorf("unexpected attachment %+v data %q", att.Attachment, att.Data)
	}
	if safeKeyName(att.Name) != "_invoice.pdf" {
		t.Errorf("safeKeyName = %q", safeKeyName(att.Name))
	}

	p, err = Parse(plainMessage)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "Membership fees – 2027" {
		t.Errorf("subject = %q", p.Subject)
	}
	if p.ThreadRoot() != "<root-1@example.com>" {
		t.Errorf("root of a new message should be itself, got %q", p.ThreadRoot())
	}
	if len(p.Attachments) != 0 {
		t.Errorf("plain message should have no attachments")
	}
}

func TestHashIDNormalises(t *testing.T) {
	if HashID("<ABC@Example.com>") != HashID(" abc@example.com ") {
		t.Error("HashID should ignore case, brackets and spaces")
	}
}

func TestClassify(t *testing.T) {
	mb := &Mailbox{Allowlist: []string{"bank.com.au"}, Blocklist: []string{"pest@example.net", "spam.biz"}}
	tests := []struct {
		name   string
		v      Verdicts
		sender string
		want   string
	}{
		{"clean", passVerdicts(), "alex@example.com", StatusInbox},
		{"virus beats allowlist", Verdicts{Virus: "FAIL"}, "alerts@bank.com.au", StatusQuarantine},
		{"allowlist beats spam", Verdicts{Spam: "FAIL"}, "alerts@mail.bank.com.au", StatusInbox},
		{"dmarc reject", Verdicts{DMARC: "FAIL", DMARCPolicy: "reject"}, "ceo@example.com", StatusSpam},
		{"dmarc quarantine", Verdicts{DMARC: "FAIL", DMARCPolicy: "QUARANTINE"}, "ceo@example.com", StatusSpam},
		{"dmarc none", Verdicts{DMARC: "FAIL", DMARCPolicy: "none"}, "ceo@example.com", StatusInbox},
		{"spam verdict", Verdicts{Spam: "FAIL"}, "x@example.com", StatusSpam},
		{"blocked address", passVerdicts(), "Pest@Example.net", StatusSpam},
		{"blocked domain", passVerdicts(), "a@spam.biz", StatusSpam},
		{"domain entry is not a suffix match", passVerdicts(), "a@notspam.biz", StatusInbox},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Classify(tt.v, mb, tt.sender); got != tt.want {
				t.Fatalf("Classify() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	cfg, err := ParseConfig([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(testDomain); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.Find("FINANCE@eurekacycling.org.au") == nil {
		t.Error("alias lookup should be case-insensitive")
	}

	bad := []string{
		`[{"address": "Treasurer@eurekacycling.org.au", "displayName": "T", "holders": []}]`,
		`[{"address": "t@other.org", "displayName": "T", "holders": []}]`,
		`[{"address": "t@eurekacycling.org.au", "displayName": "T", "holders": [{"email": "p@eurekacycling.org.au", "forward": true}]}]`,
		`[{"address": "t@eurekacycling.org.au", "displayName": "T", "holders": []}, {"address": "u@eurekacycling.org.au", "displayName": "U", "aliases": ["t@eurekacycling.org.au"], "holders": []}]`,
		`[{"address": "t@eurekacycling.org.au", "holders": []}]`,
	}
	for _, b := range bad {
		cfg, err := ParseConfig([]byte(b))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Validate(testDomain) == nil {
			t.Errorf("expected validation error for %s", b)
		}
	}
}

func TestBuildForward(t *testing.T) {
	mb := Mailbox{Address: "treasurer@eurekacycling.org.au", DisplayName: "Eureka Cycling Treasurer"}
	out, err := BuildForward(plainMessage, ForwardOptions{
		Mailbox:     mb,
		FromAddress: "forwarder@eurekacycling.org.au",
		MessageURL:  "https://committee.example/mail?x=1",
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(string(out)))
	if err != nil {
		t.Fatalf("forward is not a valid message: %v", err)
	}
	from, err := msg.Header.AddressList("From")
	if err != nil || len(from) != 1 {
		t.Fatalf("bad From: %v", err)
	}
	if from[0].Address != "forwarder@eurekacycling.org.au" || from[0].Name != "Alex Rider via Eureka Cycling Treasurer" {
		t.Errorf("From = %+v", from[0])
	}
	if got := msg.Header.Get("Reply-To"); got != `"Alex Rider" <alex@example.com>` {
		t.Errorf("Reply-To = %q", got)
	}
	if got := msg.Header.Get("To"); got != "Treasurer@eurekacycling.org.au" {
		t.Errorf("To should be unchanged, got %q", got)
	}
	if msg.Header.Get("DKIM-Signature") != "" {
		t.Error("DKIM-Signature should be removed")
	}
	if msg.Header.Get(ForwardedHeader) != mb.Address {
		t.Error("forwarded marker missing")
	}
	if !HasForwardedHeader(out) {
		t.Error("HasForwardedHeader should detect our marker")
	}
	text := string(out)
	if !strings.Contains(text, "Content-Type: text/plain; charset=utf-8\r\n\r\nHello treasurer.") {
		t.Error("original content headers and body should be wrapped intact")
	}
	if !strings.Contains(text, "https://committee.example/mail?x=1") {
		t.Error("footer link missing")
	}
	if strings.Count(text, "MIME-Version") != 1 {
		t.Error("MIME-Version should appear once")
	}
}

func TestHandleInboundStoresThreadsAndForwards(t *testing.T) {
	ctx := context.Background()
	in, store, sender := newTestIngester(t)
	putRaw(t, store, "raw/ses-1", plainMessage)
	received := time.Date(2026, 10, 25, 22, 0, 1, 0, time.UTC)

	inbound := Inbound{
		RawKey:     "raw/ses-1",
		Recipients: []string{"Treasurer@eurekacycling.org.au", "finance@eurekacycling.org.au", "nobody@eurekacycling.org.au"},
		Verdicts:   passVerdicts(),
		ReceivedAt: received,
	}
	if err := in.HandleInbound(ctx, inbound); err != nil {
		t.Fatal(err)
	}

	treasurer := "treasurer@eurekacycling.org.au"
	if got := len(store.keys("mailboxes/" + treasurer + "/msgs/")); got != 1 {
		t.Fatalf("treasurer messages = %d, want 1 (alias must not duplicate)", got)
	}
	if got := len(store.keys("mailboxes/unrouted/msgs/")); got != 1 {
		t.Fatalf("unrouted messages = %d, want 1", got)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("forwards = %d, want 1 (unrouted is never forwarded)", len(sender.sent))
	}
	fwd := sender.sent[0]
	if strings.Join(fwd.destinations, ",") != "jo@example.com" {
		t.Errorf("destinations = %v (holder without forward must be skipped)", fwd.destinations)
	}
	if fwd.source != "forwarder@eurekacycling.org.au" {
		t.Errorf("source = %s", fwd.source)
	}

	thread := loadThread(t, store, treasurer, "<root-1@example.com>")
	if len(thread.MessageKeys) != 1 || thread.Subject != "Membership fees – 2027" {
		t.Errorf("unexpected thread %+v", thread)
	}
	if markers := store.keys("mailboxes/" + treasurer + "/thread-index/"); len(markers) != 1 || markers[0] != thread.IndexKey {
		t.Errorf("thread index markers = %v, want [%s]", markers, thread.IndexKey)
	}

	// A retried invocation must not store or forward again.
	if err := in.HandleInbound(ctx, inbound); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 {
		t.Errorf("retry forwarded again: %d forwards", len(sender.sent))
	}
	if got := len(store.keys("mailboxes/" + treasurer + "/msgs/")); got != 1 {
		t.Errorf("retry duplicated message: %d", got)
	}

	// The holder's reply via SMTP send-as joins the same thread.
	putRaw(t, store, "sent-raw/treasurer%40eurekacycling.org.au/abc", replyWithAttachment)
	if err := in.HandleSent(ctx, "sent-raw/treasurer@eurekacycling.org.au/abc", received.Add(time.Hour)); err == nil {
		t.Fatal("expected missing object error for unescaped key")
	}
	putRaw(t, store, "sent-raw/treasurer@eurekacycling.org.au/abc", replyWithAttachment)
	if err := in.HandleSent(ctx, "sent-raw/treasurer@eurekacycling.org.au/abc", received.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	thread = loadThread(t, store, treasurer, "<root-1@example.com>")
	if len(thread.MessageKeys) != 2 {
		t.Fatalf("thread should hold both directions, got %d", len(thread.MessageKeys))
	}
	if !thread.LastActivity.Equal(received.Add(time.Hour)) {
		t.Errorf("last activity = %v", thread.LastActivity)
	}
	if markers := store.keys("mailboxes/" + treasurer + "/thread-index/"); len(markers) != 1 || markers[0] != thread.IndexKey {
		t.Errorf("old thread marker not replaced: %v", markers)
	}

	obj, err := store.Get(ctx, thread.MessageKeys[1])
	if err != nil {
		t.Fatal(err)
	}
	var sent Message
	if err := json.Unmarshal(obj.Data, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Direction != DirectionOut || sent.FromMismatch || len(sent.Attachments) != 1 {
		t.Errorf("unexpected sent message %+v", sent)
	}
	if _, err := store.Get(ctx, sent.Attachments[0].Key); err != nil {
		t.Errorf("attachment not stored at %s", sent.Attachments[0].Key)
	}
	if strings.Contains(sent.Attachments[0].Key, "..") {
		t.Errorf("attachment key not sanitised: %s", sent.Attachments[0].Key)
	}
}

func TestHandleInboundSpamIsStoredButNotForwarded(t *testing.T) {
	ctx := context.Background()
	in, store, sender := newTestIngester(t)
	putRaw(t, store, "raw/ses-2", plainMessage)
	v := passVerdicts()
	v.Spam = "FAIL"
	if err := in.HandleInbound(ctx, Inbound{RawKey: "raw/ses-2", Recipients: []string{"info@eurekacycling.org.au"}, Verdicts: v, ReceivedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 {
		t.Error("spam must not be forwarded")
	}
	keys := store.keys("mailboxes/info@eurekacycling.org.au/msgs/")
	if len(keys) != 1 {
		t.Fatalf("spam should be stored, got %d", len(keys))
	}
	if store.objects[keys[0]].tags[statusTag] != StatusSpam || store.objects["raw/ses-2"].tags[statusTag] != StatusSpam {
		t.Error("spam message and raw should be tagged for lifecycle expiry")
	}
	if len(store.keys("mailboxes/info@eurekacycling.org.au/threads/")) != 0 {
		t.Error("spam must not create threads")
	}
}

func TestHandleInboundLoopGuard(t *testing.T) {
	ctx := context.Background()
	in, store, sender := newTestIngester(t)
	forwarded, err := BuildForward(plainMessage, ForwardOptions{Mailbox: Mailbox{Address: "info@eurekacycling.org.au", DisplayName: "Info"}, FromAddress: "forwarder@eurekacycling.org.au"})
	if err != nil {
		t.Fatal(err)
	}
	putRaw(t, store, "raw/ses-3", forwarded)
	if err := in.HandleInbound(ctx, Inbound{RawKey: "raw/ses-3", Recipients: []string{"info@eurekacycling.org.au"}, Verdicts: passVerdicts(), ReceivedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 || len(store.keys("mailboxes/")) != 0 {
		t.Error("already-forwarded mail must be dropped")
	}
}

func TestHandleInboundForwardFailureIsRetried(t *testing.T) {
	ctx := context.Background()
	in, store, sender := newTestIngester(t)
	putRaw(t, store, "raw/ses-4", plainMessage)
	inbound := Inbound{RawKey: "raw/ses-4", Recipients: []string{"info@eurekacycling.org.au"}, Verdicts: passVerdicts(), ReceivedAt: time.Now()}

	sender.err = errors.New("throttled")
	if err := in.HandleInbound(ctx, inbound); err == nil {
		t.Fatal("expected error so Lambda retries")
	}
	sender.err = nil
	if err := in.HandleInbound(ctx, inbound); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("retry should forward once, got %d", len(sender.sent))
	}
	thread := loadThread(t, store, "info@eurekacycling.org.au", "<root-1@example.com>")
	if len(thread.MessageKeys) != 1 {
		t.Errorf("retry duplicated thread entry: %v", thread.MessageKeys)
	}
}

func TestThreadUpdateRetriesOnConflict(t *testing.T) {
	ctx := context.Background()
	in, store, _ := newTestIngester(t)
	putRaw(t, store, "raw/ses-5", plainMessage)
	store.conflictOnce[threadKey("info@eurekacycling.org.au", HashID("<root-1@example.com>"))] = true
	if err := in.HandleInbound(ctx, Inbound{RawKey: "raw/ses-5", Recipients: []string{"info@eurekacycling.org.au"}, Verdicts: passVerdicts(), ReceivedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	thread := loadThread(t, store, "info@eurekacycling.org.au", "<root-1@example.com>")
	if len(thread.MessageKeys) != 1 {
		t.Errorf("thread not written after conflict: %+v", thread)
	}
}

func TestHandleSentFlagsFromMismatch(t *testing.T) {
	ctx := context.Background()
	in, store, _ := newTestIngester(t)
	putRaw(t, store, "sent-raw/info@eurekacycling.org.au/x", replyWithAttachment)
	if err := in.HandleSent(ctx, "sent-raw/info@eurekacycling.org.au/x", time.Now()); err != nil {
		t.Fatal(err)
	}
	keys := store.keys("mailboxes/info@eurekacycling.org.au/msgs/")
	if len(keys) != 1 {
		t.Fatalf("messages = %d", len(keys))
	}
	var msg Message
	if err := json.Unmarshal(store.objects[keys[0]].data, &msg); err != nil {
		t.Fatal(err)
	}
	if !msg.FromMismatch {
		t.Error("treasurer@ mail captured under info@ should be flagged")
	}
}

func TestMailboxFromSentKey(t *testing.T) {
	if got, err := mailboxFromSentKey("sent-raw/Info@eurekacycling.org.au/2026/abc"); err != nil || got != "info@eurekacycling.org.au" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"raw/abc", "sent-raw/", "sent-raw/noslash"} {
		if _, err := mailboxFromSentKey(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
