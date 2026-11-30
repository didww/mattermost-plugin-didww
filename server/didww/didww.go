// Package didww talks to DIDWW: the API v3 for account management and the SMS OUT API for
// sending messages. The rest of the plugin only sees the small interfaces defined here, so it
// can be tested without the network.
package didww

import (
	"context"
	"errors"
	"strings"
	"unicode"
)

// ErrNotConfigured is returned when the credentials a call needs are missing from the plugin settings.
var ErrNotConfigured = errors.New("not configured")

// ErrNotFound is returned when a DID or country doesn't exist on the account.
var ErrNotFound = errors.New("not found")

// ErrOrderUnconfirmed means DIDWW didn't answer an order request in time: the order may or
// may not have been placed.
var ErrOrderUnconfirmed = errors.New("order unconfirmed")

// Balance is the account's prepaid balance, as decimal strings in the account currency.
type Balance struct {
	TotalBalance string
	Balance      string
	Credit       string
}

// DID is a phone number rented on the account.
type DID struct {
	ID           string
	Number       string
	Description  string
	Terminated   bool
	Blocked      bool
	AwaitingReg  bool
	VoiceTrunk   string
	ChannelCount int
}

// SKU is a purchasable variant of a DID group.
type SKU struct {
	ID               string
	SetupPrice       string
	MonthlyPrice     string
	ChannelsIncluded int
}

// CoverageGroup is a DID group (numbers for one area) that can be bought.
type CoverageGroup struct {
	ID       string
	AreaName string
	Prefix   string
	Features []string
	SKUs     []SKU
}

// Order is the result of buying numbers.
type Order struct {
	ID        string
	Amount    string
	Status    string
	Reference string
}

// Trunk is a Voice IN trunk that DIDs can be routed to.
type Trunk struct {
	ID   string
	Name string
}

// AccountAPI is the subset of the DIDWW API v3 the slash commands use.
type AccountAPI interface {
	Balance(ctx context.Context) (*Balance, error)
	// ListDIDs lists up to limit of the account's numbers, in order; digits, if set, keeps
	// those that contain it. more reports that there may be further matches.
	ListDIDs(ctx context.Context, digits string, limit int) (dids []DID, more bool, err error)
	Coverage(ctx context.Context, countryISO, areaName string, limit int) ([]CoverageGroup, error)
	BuySKU(ctx context.Context, skuID string) (*Order, error)
	ListVoiceTrunks(ctx context.Context, limit int) ([]Trunk, error)
	AssignVoiceTrunk(ctx context.Context, number, trunkID string) error
}

// SMSSender sends one SMS through a DIDWW SMS HTTP OUT trunk.
type SMSSender interface {
	Send(ctx context.Context, from, to, text string) error
}

// NormalizeNumber reduces a phone number to its digits, the form DIDWW uses in the API and in
// call events. SMS webhooks may add a leading "+", users may type spaces or dashes.
func NormalizeNumber(number string) string {
	var b strings.Builder
	for _, r := range number {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// IsValidNumber reports whether a normalized number has a plausible E.164 length.
func IsValidNumber(number string) bool {
	return len(number) >= 6 && len(number) <= 15 && NormalizeNumber(number) == number
}

// NormalizeSender is NormalizeNumber for the sender of an inbound SMS, which can be an
// alphanumeric sender ID ("Google", "AMZN2") instead of a phone number. A sender ID keeps its
// letters, digits, spaces, "-" and "&"; everything else is dropped, so the name can't carry
// mentions or markdown into a post.
func NormalizeSender(sender string) string {
	if !strings.ContainsFunc(sender, unicode.IsLetter) {
		return NormalizeNumber(sender)
	}
	var b strings.Builder
	for _, r := range sender {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '-' || r == '&' {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// IsSenderID reports whether a normalized sender is an alphanumeric sender ID, which can't
// be called or sent an SMS.
func IsSenderID(sender string) bool {
	return sender != "" && NormalizeNumber(sender) != sender
}

// FormatNumber renders a normalized number or sender ID for display.
func FormatNumber(number string) string {
	if number == "" {
		return "unknown"
	}
	if IsSenderID(number) {
		return number
	}
	return "+" + number
}
