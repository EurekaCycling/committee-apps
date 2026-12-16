package mail

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strings"
	"time"
)

const (
	DirectionIn  = "in"
	DirectionOut = "out"

	StatusInbox      = "inbox"
	StatusSpam       = "spam"
	StatusQuarantine = "quarantine"

	maxMimeDepth = 10
)

// Verdicts are the SES receipt scan results for inbound mail.
type Verdicts struct {
	Spam        string `json:"spam"`
	Virus       string `json:"virus"`
	SPF         string `json:"spf"`
	DKIM        string `json:"dkim"`
	DMARC       string `json:"dmarc"`
	DMARCPolicy string `json:"dmarcPolicy,omitempty"`
}

type Attachment struct {
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	Size        int    `json:"size"`
	Key         string `json:"key,omitempty"`
}

// Message is the stored metadata for one message in one mailbox.
type Message struct {
	ID           string       `json:"id"`
	Mailbox      string       `json:"mailbox"`
	Direction    string       `json:"direction"`
	Status       string       `json:"status"`
	MessageID    string       `json:"messageId"`
	ThreadID     string       `json:"threadId"`
	From         string       `json:"from"`
	To           []string     `json:"to"`
	Cc           []string     `json:"cc,omitempty"`
	Subject      string       `json:"subject"`
	Date         time.Time    `json:"date"`
	ReceivedAt   time.Time    `json:"receivedAt"`
	Size         int          `json:"size"`
	Verdicts     *Verdicts    `json:"verdicts,omitempty"`
	Attachments  []Attachment `json:"attachments,omitempty"`
	RawKey       string       `json:"rawKey"`
	FromMismatch bool         `json:"fromMismatch,omitempty"`
}

type parsedAttachment struct {
	Attachment
	Data []byte
}

// Parsed is a raw message reduced to what the mail pipeline needs.
type Parsed struct {
	Header      mail.Header
	From        *mail.Address
	To          []string
	Cc          []string
	Subject     string
	Date        time.Time
	MessageID   string
	InReplyTo   string
	References  []string
	Attachments []parsedAttachment
	Size        int
}

var messageIDPattern = regexp.MustCompile(`<[^<>\s]+>`)

func Parse(raw []byte) (*Parsed, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse message: %w", err)
	}
	p := &Parsed{Header: msg.Header, Size: len(raw)}

	decoder := mime.WordDecoder{}
	if subject, err := decoder.DecodeHeader(msg.Header.Get("Subject")); err == nil {
		p.Subject = subject
	} else {
		p.Subject = msg.Header.Get("Subject")
	}
	if from, err := msg.Header.AddressList("From"); err == nil && len(from) > 0 {
		p.From = from[0]
	}
	p.To = addressStrings(msg.Header, "To")
	p.Cc = addressStrings(msg.Header, "Cc")
	if date, err := msg.Header.Date(); err == nil {
		p.Date = date.UTC()
	}
	p.MessageID = firstMessageID(msg.Header.Get("Message-Id"))
	p.InReplyTo = firstMessageID(msg.Header.Get("In-Reply-To"))
	p.References = messageIDPattern.FindAllString(msg.Header.Get("References"), -1)

	body, err := io.ReadAll(msg.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	p.Attachments = collectAttachments(
		msg.Header.Get("Content-Type"),
		msg.Header.Get("Content-Disposition"),
		msg.Header.Get("Content-Transfer-Encoding"),
		body, 0, true)
	return p, nil
}

// FromAddress is the lowercase sender address, or empty.
func (p *Parsed) FromAddress() string {
	if p.From == nil {
		return ""
	}
	return NormaliseAddress(p.From.Address)
}

// ThreadRoot is the Message-ID that identifies the conversation: the first
// References entry, else In-Reply-To, else the message itself.
func (p *Parsed) ThreadRoot() string {
	if len(p.References) > 0 {
		return p.References[0]
	}
	if p.InReplyTo != "" {
		return p.InReplyTo
	}
	return p.MessageID
}

// HashID turns a Message-ID into a short, key-safe identifier.
func HashID(messageID string) string {
	normalised := strings.ToLower(strings.Trim(strings.TrimSpace(messageID), "<>"))
	sum := sha256.Sum256([]byte(normalised))
	return hex.EncodeToString(sum[:16])
}

func addressStrings(header mail.Header, key string) []string {
	list, err := header.AddressList(key)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, addr := range list {
		out = append(out, NormaliseAddress(addr.Address))
	}
	return out
}

func firstMessageID(value string) string {
	if id := messageIDPattern.FindString(value); id != "" {
		return id
	}
	return strings.TrimSpace(value)
}

func collectAttachments(contentType, disposition, encoding string, body []byte, depth int, top bool) []parsedAttachment {
	if depth > maxMimeDepth {
		return nil
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = "text/plain"
		params = map[string]string{}
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		var out []parsedAttachment
		for {
			part, err := reader.NextRawPart()
			if err != nil {
				break
			}
			partBody, err := io.ReadAll(part)
			if err != nil {
				break
			}
			out = append(out, collectAttachments(
				part.Header.Get("Content-Type"),
				part.Header.Get("Content-Disposition"),
				part.Header.Get("Content-Transfer-Encoding"),
				partBody, depth+1, false)...)
		}
		return out
	}

	dispositionType, dispositionParams, _ := mime.ParseMediaType(disposition)
	name := dispositionParams["filename"]
	if name == "" {
		name = params["name"]
	}
	isAttachment := dispositionType == "attachment" || (name != "" && !top)
	if !isAttachment {
		return nil
	}
	if decoded, err := (&mime.WordDecoder{}).DecodeHeader(name); err == nil {
		name = decoded
	}
	if name == "" {
		name = "attachment"
	}
	data := decodeTransfer(encoding, body)
	return []parsedAttachment{{
		Attachment: Attachment{Name: name, ContentType: mediaType, Size: len(data)},
		Data:       data,
	}}
}

func decodeTransfer(encoding string, body []byte) []byte {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		cleaned := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, string(body))
		if data, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
			return data
		}
		if data, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(cleaned, "=")); err == nil {
			return data
		}
		return body
	case "quoted-printable":
		if data, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(body))); err == nil {
			return data
		}
		return body
	default:
		return body
	}
}

// safeKeyName keeps attachment names readable in S3 keys without path tricks.
func safeKeyName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	name = strings.TrimLeft(name, ".")
	if len(name) > 200 {
		name = name[:200]
	}
	if name == "" {
		return "attachment"
	}
	return name
}
