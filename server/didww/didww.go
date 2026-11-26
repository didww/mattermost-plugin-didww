// Package didww talks to DIDWW: the API v3 for account management and the SMS OUT API for
// sending messages. The rest of the plugin only sees the small interfaces defined here, so it
// can be tested without the network.
package didww

import (
	"context"
	"errors"
	"strings"
)

// ErrNotConfigured is returned when the credentials a call needs are missing from the plugin settings.
var ErrNotConfigured = errors.New("not configured")

// ErrNotFound is returned when a DID or country doesn't exist on the account.
var ErrNotFound = errors.New("not found")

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
	ListDIDs(ctx context.Context, numberPrefix string, limit int) ([]DID, error)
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

// FormatNumber renders a normalized number for display.
func FormatNumber(number string) string {
	if number == "" {
		return "unknown"
	}
	return "+" + number
}
