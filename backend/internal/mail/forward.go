package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/mail"
	"strings"
)

// ForwardedHeader marks mail we have forwarded, so it is never forwarded again.
const ForwardedHeader = "X-Eureka-Forwarded"

type headerField struct {
	name string
	raw  string // full field including folded lines, without the final CRLF
}

// Headers removed from the forwarded copy: we replace the sender identity, and
// signatures would fail once headers change.
var droppedForwardHeaders = map[string]bool{
	"from":                 true,
	"reply-to":             true,
	"sender":               true,
	"return-path":          true,
	"dkim-signature":       true,
	"x-ses-receipt":        true,
	"x-ses-dkim-signature": true,
}

type ForwardOptions struct {
	Mailbox Mailbox
	// FromAddress is the club address used in the From header of forwards. It
	// is not the role address, so mail clients that know the role address as a
	// send-as identity do not show forwards as sent by "me".
	FromAddress string
	MessageURL  string
}

// BuildForward rewrites a received message for forwarding to a holder. The
// original To/Cc stay so clients pick the role address when replying, Reply-To
// points at the original sender, and the original content is wrapped in a
// multipart/mixed with a short footer part.
func BuildForward(raw []byte, opts ForwardOptions) ([]byte, error) {
	headerBlock, body := splitMessage(raw)
	fields := parseHeaderFields(headerBlock)

	var originalFrom, originalReplyTo string
	var outer, content []headerField
	for _, f := range fields {
		lower := strings.ToLower(f.name)
		switch {
		case lower == "from":
			originalFrom = fieldValue(f)
		case lower == "reply-to":
			originalReplyTo = fieldValue(f)
		}
		switch {
		case droppedForwardHeaders[lower], strings.HasPrefix(lower, "arc-"):
			continue
		case lower == "mime-version":
			continue
		case strings.HasPrefix(lower, "content-"):
			content = append(content, f)
		default:
			outer = append(outer, f)
		}
	}
	if originalFrom == "" {
		return nil, fmt.Errorf("message has no From header")
	}

	senderName := originalFrom
	if parsed, err := mail.ParseAddress(originalFrom); err == nil {
		senderName = parsed.Name
		if senderName == "" {
			senderName = parsed.Address
		}
	}
	replyTo := originalReplyTo
	if replyTo == "" {
		replyTo = originalFrom
	}
	from := mail.Address{
		Name:    fmt.Sprintf("%s via %s", senderName, opts.Mailbox.DisplayName),
		Address: opts.FromAddress,
	}

	boundary, err := randomBoundary()
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	writeHeader := func(name, value string) {
		buf.WriteString(name + ": " + value + "\r\n")
	}
	writeHeader("From", from.String())
	writeHeader("Reply-To", replyTo)
	for _, f := range outer {
		buf.WriteString(f.raw + "\r\n")
	}
	writeHeader(ForwardedHeader, opts.Mailbox.Address)
	writeHeader("MIME-Version", "1.0")
	writeHeader("Content-Type", fmt.Sprintf("multipart/mixed; boundary=\"%s\"", boundary))
	buf.WriteString("\r\n")

	buf.WriteString("--" + boundary + "\r\n")
	if len(content) == 0 {
		buf.WriteString("Content-Type: text/plain; charset=us-ascii\r\n")
	}
	for _, f := range content {
		buf.WriteString(f.raw + "\r\n")
	}
	buf.WriteString("\r\n")
	buf.Write(body)
	if !bytes.HasSuffix(body, []byte("\n")) {
		buf.WriteString("\r\n")
	}

	buf.WriteString("--" + boundary + "\r\n")
	buf.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	buf.WriteString("Content-Disposition: inline\r\n\r\n")
	buf.WriteString(forwardFooter(opts))
	buf.WriteString("--" + boundary + "--\r\n")
	return buf.Bytes(), nil
}

func forwardFooter(opts ForwardOptions) string {
	var b strings.Builder
	b.WriteString("-- \r\n")
	fmt.Fprintf(&b, "Sent to %s and forwarded to you as its holder.\r\n", opts.Mailbox.Address)
	fmt.Fprintf(&b, "Reply from %s (committee app or your send-as setup).\r\n", opts.Mailbox.Address)
	b.WriteString("Replying from your personal address shares that address with the sender.\r\n")
	if opts.MessageURL != "" {
		fmt.Fprintf(&b, "View in the club inbox: %s\r\n", opts.MessageURL)
	}
	return b.String()
}

// HasForwardedHeader reports whether a message has already been through our
// forwarder.
func HasForwardedHeader(raw []byte) bool {
	headerBlock, _ := splitMessage(raw)
	for _, f := range parseHeaderFields(headerBlock) {
		if strings.EqualFold(f.name, ForwardedHeader) {
			return true
		}
	}
	return false
}

func splitMessage(raw []byte) ([]byte, []byte) {
	if i := bytes.Index(raw, []byte("\r\n\r\n")); i >= 0 {
		return raw[:i], raw[i+4:]
	}
	if i := bytes.Index(raw, []byte("\n\n")); i >= 0 {
		return raw[:i], raw[i+2:]
	}
	return raw, nil
}

func parseHeaderFields(block []byte) []headerField {
	lines := strings.Split(strings.ReplaceAll(string(block), "\r\n", "\n"), "\n")
	var fields []headerField
	for _, line := range lines {
		if line == "" {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && len(fields) > 0 {
			fields[len(fields)-1].raw += "\r\n" + line
			continue
		}
		colon := strings.Index(line, ":")
		if colon <= 0 {
			continue
		}
		fields = append(fields, headerField{name: strings.TrimSpace(line[:colon]), raw: line})
	}
	return fields
}

func fieldValue(f headerField) string {
	value := f.raw[strings.Index(f.raw, ":")+1:]
	value = strings.ReplaceAll(value, "\r\n", "")
	return strings.TrimSpace(value)
}

func randomBoundary() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "eureka-fwd-" + hex.EncodeToString(b), nil
}
