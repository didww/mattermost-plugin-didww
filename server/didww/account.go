package didww

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	sdk "github.com/didww/didww-api-3-go-sdk/v3"
	"github.com/didww/didww-api-3-go-sdk/v3/resource"
	"github.com/didww/didww-api-3-go-sdk/v3/resource/orderitem"
	"github.com/pkg/errors"
)

// apiTimeout bounds every DIDWW API call; slash commands time out after 30 seconds on the client.
const apiTimeout = 20 * time.Second

type sdkAccount struct {
	client *sdk.Client
}

// NewAccountAPI returns an AccountAPI backed by the official Go SDK. environment is
// "production" or "sandbox".
func NewAccountAPI(apiKey, environment string) (AccountAPI, error) {
	if apiKey == "" {
		return nil, ErrNotConfigured
	}
	env := sdk.Production
	if environment == "sandbox" {
		env = sdk.Sandbox
	}
	client, err := sdk.NewClient(apiKey,
		sdk.WithEnvironment(env),
		sdk.WithHTTPClient(&http.Client{Timeout: apiTimeout}),
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create DIDWW client")
	}
	return &sdkAccount{client: client}, nil
}

func (a *sdkAccount) Balance(ctx context.Context) (*Balance, error) {
	b, err := a.client.Balance().Find(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get balance")
	}
	return &Balance{TotalBalance: b.TotalBalance, Balance: b.Balance, Credit: b.Credit}, nil
}

// The API's "number" filter matches whole numbers only, so a search by part of a number reads
// the account's numbers page by page and filters them here, up to didScanPages pages.
const (
	didPageSize  = 100
	didScanPages = 20
)

func (a *sdkAccount) ListDIDs(ctx context.Context, digits string, limit int) ([]DID, bool, error) {
	if digits == "" {
		dids, err := a.listDIDPage(ctx, 1, limit)
		return dids, len(dids) == limit, err
	}

	var out []DID
	for page := 1; page <= didScanPages; page++ {
		dids, err := a.listDIDPage(ctx, page, didPageSize)
		if err != nil {
			return nil, false, err
		}
		for _, d := range dids {
			if !strings.Contains(d.Number, digits) {
				continue
			}
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, d)
		}
		if len(dids) < didPageSize {
			return out, false, nil
		}
	}
	return out, true, nil
}

func (a *sdkAccount) listDIDPage(ctx context.Context, page, size int) ([]DID, error) {
	dids, err := a.client.DIDs().List(ctx, sdk.NewQueryParams().Include("voice_in_trunk").Sort("number").Page(page, size))
	if err != nil {
		return nil, errors.Wrap(err, "failed to list DIDs")
	}
	out := make([]DID, 0, len(dids))
	for _, d := range dids {
		out = append(out, convertDID(d))
	}
	return out, nil
}

func convertDID(d *resource.DID) DID {
	out := DID{
		ID:           d.ID,
		Number:       d.Number,
		Terminated:   d.Terminated,
		Blocked:      d.Blocked,
		AwaitingReg:  d.AwaitingRegistration,
		ChannelCount: d.ChannelsIncludedCount + d.DedicatedChannelsCount,
	}
	if d.Description != nil {
		out.Description = *d.Description
	}
	if d.VoiceInTrunk != nil {
		out.VoiceTrunk = d.VoiceInTrunk.Name
	}
	return out
}

func (a *sdkAccount) Coverage(ctx context.Context, countryISO, areaName string, limit int) ([]CoverageGroup, error) {
	countries, err := a.client.Countries().List(ctx, sdk.NewQueryParams().Filter("iso", strings.ToUpper(countryISO)))
	if err != nil {
		return nil, errors.Wrap(err, "failed to look up country")
	}
	if len(countries) == 0 {
		return nil, ErrNotFound
	}

	params := sdk.NewQueryParams().
		Filter("country.id", countries[0].ID).
		Include("stock_keeping_units").
		Page(1, limit)
	if areaName != "" {
		params = params.Filter("area_name", areaName)
	}
	groups, err := a.client.DIDGroups().List(ctx, params)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list DID groups")
	}

	out := make([]CoverageGroup, 0, len(groups))
	for _, g := range groups {
		cg := CoverageGroup{ID: g.ID, AreaName: g.AreaName, Prefix: g.Prefix}
		for _, f := range g.Features {
			cg.Features = append(cg.Features, string(f))
		}
		for _, s := range g.StockKeepingUnits {
			cg.SKUs = append(cg.SKUs, SKU{
				ID:               s.ID,
				SetupPrice:       s.SetupPrice,
				MonthlyPrice:     s.MonthlyPrice,
				ChannelsIncluded: s.ChannelsIncludedCount,
			})
		}
		out = append(out, cg)
	}
	return out, nil
}

func (a *sdkAccount) BuySKU(ctx context.Context, skuID string) (*Order, error) {
	order, err := a.client.Orders().Create(ctx, &resource.Order{
		Items: []orderitem.OrderItem{&orderitem.DidOrderItem{SkuID: skuID, Qty: 1}},
	})
	if err != nil {
		if isTimeout(err) {
			return nil, fmt.Errorf("%w: %w", ErrOrderUnconfirmed, err)
		}
		return nil, errors.Wrap(err, "failed to create order")
	}
	return &Order{ID: order.ID, Amount: order.Amount, Status: string(order.Status), Reference: order.Reference}, nil
}

// isTimeout reports whether a request ran out of time, in which case DIDWW may still have
// carried it out.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

func (a *sdkAccount) ListVoiceTrunks(ctx context.Context, limit int) ([]Trunk, error) {
	trunks, err := a.client.VoiceInTrunks().List(ctx, sdk.NewQueryParams().Sort("name").Page(1, limit))
	if err != nil {
		return nil, errors.Wrap(err, "failed to list trunks")
	}
	out := make([]Trunk, 0, len(trunks))
	for _, t := range trunks {
		out = append(out, Trunk{ID: t.ID, Name: t.Name})
	}
	return out, nil
}

func (a *sdkAccount) AssignVoiceTrunk(ctx context.Context, number, trunkID string) error {
	dids, err := a.client.DIDs().List(ctx, sdk.NewQueryParams().Filter("number", number).Page(1, 1))
	if err != nil {
		return errors.Wrap(err, "failed to look up DID")
	}
	if len(dids) == 0 || dids[0].Number != number {
		return ErrNotFound
	}
	_, err = a.client.DIDs().Update(ctx, &resource.DID{ID: dids[0].ID, VoiceInTrunkID: trunkID})
	return errors.Wrap(err, "failed to assign trunk")
}
