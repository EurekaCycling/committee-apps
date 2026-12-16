package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Sender sends a raw MIME message to explicit envelope recipients.
type Sender interface {
	SendRaw(ctx context.Context, source string, destinations []string, raw []byte) error
}

// Ingester stores inbound and sent mail, maintains threads and forwards inbound
// mail to mailbox holders.
type Ingester struct {
	Mail   Store // mail bucket: raw mail, messages, threads, attachments
	Data   Store // data bucket: mailbox config
	Sender Sender
	// Domain is the club mail domain, e.g. eurekacycling.org.au.
	Domain string
	// ForwardFrom is the From address used on forwarded copies.
	ForwardFrom string
	// AppURL is the committee app base URL used for links in forwards.
	AppURL string
}

// Inbound is one message received by SES.
type Inbound struct {
	RawKey     string
	Recipients []string
	Verdicts   Verdicts
	ReceivedAt time.Time
}

// Thread is the conversation index for one mailbox.
type Thread struct {
	ID           string    `json:"id"`
	Subject      string    `json:"subject"`
	Participants []string  `json:"participants"`
	LastActivity time.Time `json:"lastActivity"`
	MessageKeys  []string  `json:"messageKeys"`
	// IndexKey is the current marker under thread-index/ used to list threads
	// newest first.
	IndexKey string `json:"indexKey"`
}

const (
	statusTag           = "status"
	threadUpdateRetries = 5
)

func (in *Ingester) HandleInbound(ctx context.Context, msg Inbound) error {
	obj, err := in.Mail.Get(ctx, msg.RawKey)
	if err != nil {
		return fmt.Errorf("get %s: %w", msg.RawKey, err)
	}
	raw := obj.Data
	if HasForwardedHeader(raw) {
		fmt.Printf("Dropping %s: already forwarded (loop guard)\n", msg.RawKey)
		return nil
	}
	parsed, err := Parse(raw)
	if err != nil {
		return err
	}
	cfg, err := LoadConfig(ctx, in.Data)
	if err != nil {
		return err
	}

	// One copy per mailbox, even if several recipients map to the same one.
	type target struct {
		key string
		mb  *Mailbox
	}
	var targets []target
	seen := map[string]bool{}
	for _, recipient := range msg.Recipients {
		mb := cfg.Find(recipient)
		key := UnroutedMailbox
		if mb != nil {
			key = NormaliseAddress(mb.Address)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, target{key: key, mb: mb})
	}

	sender := parsed.FromAddress()
	for _, t := range targets {
		status := Classify(msg.Verdicts, t.mb, sender)
		verdicts := msg.Verdicts
		stored, err := in.store(ctx, storeRequest{
			mailbox:    t.key,
			parsed:     parsed,
			rawKey:     msg.RawKey,
			direction:  DirectionIn,
			status:     status,
			verdicts:   &verdicts,
			receivedAt: msg.ReceivedAt,
		})
		if err != nil {
			return err
		}
		if stored == nil {
			continue // already processed on an earlier attempt
		}
		if status != StatusInbox {
			if err := in.Mail.SetTags(ctx, msg.RawKey, map[string]string{statusTag: status}); err != nil {
				fmt.Printf("Tagging %s failed: %v\n", msg.RawKey, err)
			}
		}
		fmt.Printf("Stored %s for %s as %s\n", stored.ID, t.key, status)

		if status == StatusInbox && t.mb != nil {
			if err := in.forward(ctx, raw, *t.mb, stored); err != nil {
				return err
			}
		}
		if err := in.markProcessed(ctx, t.key, stored); err != nil {
			return err
		}
	}
	return nil
}

// HandleSent stores a message captured from a holder's SMTP send-as. The
// mailbox comes from the key prefix written by the mailbox's Mail Manager rule
// set: sent-raw/{mailbox}/...
func (in *Ingester) HandleSent(ctx context.Context, rawKey string, receivedAt time.Time) error {
	mailbox, err := mailboxFromSentKey(rawKey)
	if err != nil {
		return err
	}
	obj, err := in.Mail.Get(ctx, rawKey)
	if err != nil {
		return fmt.Errorf("get %s: %w", rawKey, err)
	}
	parsed, err := Parse(obj.Data)
	if err != nil {
		return err
	}
	cfg, err := LoadConfig(ctx, in.Data)
	if err != nil {
		return err
	}
	key := UnroutedMailbox
	mb := cfg.Find(mailbox)
	if mb != nil {
		key = NormaliseAddress(mb.Address)
	} else {
		fmt.Printf("Sent mail under %s has no configured mailbox\n", rawKey)
	}

	stored, err := in.store(ctx, storeRequest{
		mailbox:      key,
		parsed:       parsed,
		rawKey:       rawKey,
		direction:    DirectionOut,
		status:       StatusInbox,
		receivedAt:   receivedAt,
		fromMismatch: mb != nil && cfg.Find(parsed.FromAddress()) != mb,
	})
	if err != nil || stored == nil {
		return err
	}
	if stored.FromMismatch {
		fmt.Printf("Sent mail %s for %s has From %s\n", stored.ID, key, parsed.FromAddress())
	}
	fmt.Printf("Stored sent %s for %s\n", stored.ID, key)
	return in.markProcessed(ctx, key, stored)
}

// HandleSendEvent records SES bounce and complaint notifications for forwards,
// so failing holder addresses can be shown to admins.
func (in *Ingester) HandleSendEvent(ctx context.Context, notification string, at time.Time) error {
	var event struct {
		EventType string `json:"eventType"`
		Mail      struct {
			MessageID string `json:"messageId"`
		} `json:"mail"`
	}
	if err := json.Unmarshal([]byte(notification), &event); err != nil {
		return fmt.Errorf("parse SES event: %w", err)
	}
	key := fmt.Sprintf("events/%s/%s_%s_%s.json", at.UTC().Format("2006-01"), invertedTime(at),
		strings.ToLower(event.EventType), HashID(event.Mail.MessageID))
	fmt.Printf("SES %s event for %s stored at %s\n", event.EventType, event.Mail.MessageID, key)
	return in.Mail.Put(ctx, key, []byte(notification), PutOptions{ContentType: "application/json"})
}

type storeRequest struct {
	mailbox      string
	parsed       *Parsed
	rawKey       string
	direction    string
	status       string
	verdicts     *Verdicts
	receivedAt   time.Time
	fromMismatch bool
}

// store writes message metadata, attachments and the thread entry. All writes
// use deterministic keys so a retried invocation overwrites rather than
// duplicates. It returns nil when the message was already fully processed.
func (in *Ingester) store(ctx context.Context, req storeRequest) (*Message, error) {
	p := req.parsed
	messageID := p.MessageID
	if messageID == "" {
		messageID = "<" + req.rawKey + "@" + in.Domain + ">"
	}
	id := HashID(messageID)
	done, err := in.Mail.Exists(ctx, processedKey(req.mailbox, id))
	if err != nil {
		return nil, err
	}
	if done {
		fmt.Printf("Skipping %s for %s: already stored\n", id, req.mailbox)
		return nil, nil
	}

	threadRoot := p.ThreadRoot()
	if threadRoot == "" {
		threadRoot = messageID
	}
	msg := &Message{
		ID:           id,
		Mailbox:      req.mailbox,
		Direction:    req.direction,
		Status:       req.status,
		MessageID:    messageID,
		ThreadID:     HashID(threadRoot),
		From:         p.FromAddress(),
		To:           p.To,
		Cc:           p.Cc,
		Subject:      p.Subject,
		Date:         p.Date,
		ReceivedAt:   req.receivedAt.UTC(),
		Size:         p.Size,
		Verdicts:     req.verdicts,
		RawKey:       req.rawKey,
		FromMismatch: req.fromMismatch,
	}
	if msg.Date.IsZero() {
		msg.Date = msg.ReceivedAt
	}

	tags := map[string]string{}
	if req.status != StatusInbox {
		tags[statusTag] = req.status
	}
	// Attachments of quarantined (virus) mail are never extracted.
	if req.status != StatusQuarantine {
		for i, att := range p.Attachments {
			key := fmt.Sprintf("attachments/%s/%s/%02d-%s", req.mailbox, id, i, safeKeyName(att.Name))
			if err := in.Mail.Put(ctx, key, att.Data, PutOptions{ContentType: att.ContentType, Tags: tags}); err != nil {
				return nil, err
			}
			a := att.Attachment
			a.Key = key
			msg.Attachments = append(msg.Attachments, a)
		}
	} else {
		for _, att := range p.Attachments {
			msg.Attachments = append(msg.Attachments, att.Attachment)
		}
	}

	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if err := in.Mail.Put(ctx, messageKey(req.mailbox, msg.ReceivedAt, id), body, PutOptions{ContentType: "application/json", Tags: tags}); err != nil {
		return nil, err
	}

	// Spam and quarantine stay out of threads; releasing a message (phase 5)
	// adds it then.
	if req.status == StatusInbox {
		if err := in.addToThread(ctx, msg); err != nil {
			return nil, err
		}
	}
	return msg, nil
}

func (in *Ingester) markProcessed(ctx context.Context, mailbox string, msg *Message) error {
	tags := map[string]string{}
	if msg.Status != StatusInbox {
		tags[statusTag] = msg.Status
	}
	err := in.Mail.Put(ctx, processedKey(mailbox, msg.ID), []byte(messageKey(mailbox, msg.ReceivedAt, msg.ID)),
		PutOptions{ContentType: "text/plain", Tags: tags})
	return err
}

func (in *Ingester) addToThread(ctx context.Context, msg *Message) error {
	key := threadKey(msg.Mailbox, msg.ThreadID)
	msgKey := messageKey(msg.Mailbox, msg.ReceivedAt, msg.ID)
	for attempt := 0; attempt < threadUpdateRetries; attempt++ {
		var thread Thread
		etag := ""
		obj, err := in.Mail.Get(ctx, key)
		switch {
		case errors.Is(err, ErrNotFound):
			thread = Thread{ID: msg.ThreadID}
		case err != nil:
			return err
		default:
			if err := json.Unmarshal(obj.Data, &thread); err != nil {
				return fmt.Errorf("parse thread %s: %w", key, err)
			}
			etag = obj.ETag
		}

		if containsString(thread.MessageKeys, msgKey) {
			return nil
		}
		thread.MessageKeys = append(thread.MessageKeys, msgKey)
		if thread.Subject == "" {
			thread.Subject = msg.Subject
		}
		for _, addr := range append(append([]string{msg.From}, msg.To...), msg.Cc...) {
			if addr != "" && !containsString(thread.Participants, addr) {
				thread.Participants = append(thread.Participants, addr)
			}
		}
		oldIndexKey := thread.IndexKey
		if msg.ReceivedAt.After(thread.LastActivity) {
			thread.LastActivity = msg.ReceivedAt
			thread.IndexKey = threadIndexKey(msg.Mailbox, msg.ReceivedAt, msg.ThreadID)
		}

		body, err := json.Marshal(thread)
		if err != nil {
			return err
		}
		opts := PutOptions{ContentType: "application/json", IfMatch: etag, IfNoneMatch: etag == ""}
		err = in.Mail.Put(ctx, key, body, opts)
		if errors.Is(err, ErrPreconditionFailed) {
			continue // another invocation updated the thread; reload and retry
		}
		if err != nil {
			return err
		}

		// Readers should treat index markers as hints and check the thread's
		// IndexKey, as a crash here can leave a stale marker.
		if thread.IndexKey != oldIndexKey {
			if err := in.Mail.Put(ctx, thread.IndexKey, nil, PutOptions{}); err != nil {
				return err
			}
			if oldIndexKey != "" {
				if err := in.Mail.Delete(ctx, oldIndexKey); err != nil {
					fmt.Printf("Removing stale thread marker %s failed: %v\n", oldIndexKey, err)
				}
			}
		}
		return nil
	}
	return fmt.Errorf("thread %s: too many concurrent updates", key)
}

func (in *Ingester) forward(ctx context.Context, raw []byte, mb Mailbox, msg *Message) error {
	var destinations []string
	for _, holder := range mb.Holders {
		email := NormaliseAddress(holder.Email)
		if !holder.Forward || email == "" {
			continue
		}
		// Never forward back into our own domain (loop guard).
		if strings.HasSuffix(email, "@"+in.Domain) {
			fmt.Printf("Not forwarding %s to %s: same domain\n", msg.ID, email)
			continue
		}
		if !containsString(destinations, email) {
			destinations = append(destinations, email)
		}
	}
	if len(destinations) == 0 {
		return nil
	}

	messageURL := ""
	if in.AppURL != "" {
		messageURL = fmt.Sprintf("%s/mail?mailbox=%s&message=%s",
			strings.TrimRight(in.AppURL, "/"), url.QueryEscape(msg.Mailbox), msg.ID)
	}
	forwarded, err := BuildForward(raw, ForwardOptions{
		Mailbox:     mb,
		FromAddress: in.ForwardFrom,
		MessageURL:  messageURL,
	})
	if err != nil {
		return err
	}
	if err := in.Sender.SendRaw(ctx, in.ForwardFrom, destinations, forwarded); err != nil {
		return fmt.Errorf("forward %s: %w", msg.ID, err)
	}
	fmt.Printf("Forwarded %s from %s to %d holder(s)\n", msg.ID, mb.Address, len(destinations))
	return nil
}

func mailboxFromSentKey(key string) (string, error) {
	rest, ok := strings.CutPrefix(key, "sent-raw/")
	if !ok {
		return "", fmt.Errorf("unexpected sent key %q", key)
	}
	mailbox, _, ok := strings.Cut(rest, "/")
	if !ok || mailbox == "" {
		return "", fmt.Errorf("sent key %q has no mailbox segment", key)
	}
	return NormaliseAddress(mailbox), nil
}

// invertedTime sorts newest first in S3 listings.
func invertedTime(t time.Time) string {
	return fmt.Sprintf("%013d", 9999999999999-t.UnixMilli())
}

func messageKey(mailbox string, receivedAt time.Time, id string) string {
	return fmt.Sprintf("mailboxes/%s/msgs/%s_%s.json", mailbox, invertedTime(receivedAt), id)
}

func processedKey(mailbox, id string) string {
	return fmt.Sprintf("mailboxes/%s/ids/%s", mailbox, id)
}

func threadKey(mailbox, threadID string) string {
	return fmt.Sprintf("mailboxes/%s/threads/%s.json", mailbox, threadID)
}

func threadIndexKey(mailbox string, lastActivity time.Time, threadID string) string {
	return fmt.Sprintf("mailboxes/%s/thread-index/%s_%s", mailbox, invertedTime(lastActivity), threadID)
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
