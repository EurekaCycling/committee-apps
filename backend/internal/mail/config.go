package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
)

// ConfigPath is the mailbox config in the data bucket.
const ConfigPath = "mail/mailboxes.json"

// UnroutedMailbox collects mail for addresses with no configured mailbox.
const UnroutedMailbox = "unrouted"

type Holder struct {
	Sub     string `json:"sub,omitempty"`
	Email   string `json:"email"`
	Forward bool   `json:"forward"`
}

type Mailbox struct {
	Address     string   `json:"address"`
	DisplayName string   `json:"displayName"`
	Aliases     []string `json:"aliases,omitempty"`
	Holders     []Holder `json:"holders"`
	// Mail Manager resources for SMTP send-as, managed by tools/mailadmin.
	IngressPointID string   `json:"ingressPointId,omitempty"`
	RuleSetID      string   `json:"ruleSetId,omitempty"`
	Allowlist      []string `json:"allowlist,omitempty"`
	Blocklist      []string `json:"blocklist,omitempty"`
}

type Config struct {
	Mailboxes []Mailbox
}

func LoadConfig(ctx context.Context, store Store) (*Config, error) {
	obj, err := store.Get(ctx, ConfigPath)
	if errors.Is(err, ErrNotFound) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	return ParseConfig(obj.Data)
}

func ParseConfig(data []byte) (*Config, error) {
	var mailboxes []Mailbox
	if err := json.Unmarshal(data, &mailboxes); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", ConfigPath, err)
	}
	return &Config{Mailboxes: mailboxes}, nil
}

// Validate checks the config before it is saved by hand or by tooling.
func (c *Config) Validate(domain string) error {
	seen := map[string]string{}
	for _, mb := range c.Mailboxes {
		if mb.DisplayName == "" {
			return fmt.Errorf("mailbox %q has no displayName", mb.Address)
		}
		for _, address := range append([]string{mb.Address}, mb.Aliases...) {
			normalised := NormaliseAddress(address)
			if normalised != address {
				return fmt.Errorf("address %q must be lowercase with no spaces", address)
			}
			if !strings.HasSuffix(normalised, "@"+domain) {
				return fmt.Errorf("address %q is not in %s", address, domain)
			}
			if owner, ok := seen[normalised]; ok {
				return fmt.Errorf("address %q is used by both %s and %s", address, owner, mb.Address)
			}
			seen[normalised] = mb.Address
		}
		for _, holder := range mb.Holders {
			if _, err := mail.ParseAddress(holder.Email); err != nil {
				return fmt.Errorf("mailbox %s has invalid holder email %q", mb.Address, holder.Email)
			}
			if holder.Forward && strings.HasSuffix(NormaliseAddress(holder.Email), "@"+domain) {
				return fmt.Errorf("mailbox %s cannot forward to %s (same domain would loop)", mb.Address, holder.Email)
			}
		}
	}
	return nil
}

// Find returns the mailbox for an address or alias, or nil.
func (c *Config) Find(address string) *Mailbox {
	address = NormaliseAddress(address)
	for i := range c.Mailboxes {
		mb := &c.Mailboxes[i]
		if NormaliseAddress(mb.Address) == address {
			return mb
		}
		for _, alias := range mb.Aliases {
			if NormaliseAddress(alias) == address {
				return mb
			}
		}
	}
	return nil
}

func NormaliseAddress(address string) string {
	return strings.ToLower(strings.TrimSpace(address))
}

// listMatches reports whether sender matches an allow/block list entry. Entries
// are full addresses or domains; a domain also matches its subdomains.
func listMatches(list []string, sender string) bool {
	sender = NormaliseAddress(sender)
	at := strings.LastIndex(sender, "@")
	if at < 0 {
		return false
	}
	domain := sender[at+1:]
	for _, entry := range list {
		entry = NormaliseAddress(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "@") {
			if entry == sender {
				return true
			}
			continue
		}
		if domain == entry || strings.HasSuffix(domain, "."+entry) {
			return true
		}
	}
	return false
}
