// Package command implements the /didww slash command.
package command

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"

	"github.com/didww/mattermost-plugin-didww/server/didww"
	"github.com/didww/mattermost-plugin-didww/server/sms"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
)

const (
	Trigger = "didww"

	listLimit     = 50
	coverageLimit = 25
	apiTimeout    = 25 * time.Second
)

// uuidPattern matches DIDWW resource IDs (SKUs, trunks).
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var isoPattern = regexp.MustCompile(`^[A-Za-z]{2}$`)

// Permissions is the part of pluginapi.UserService the handler uses.
type Permissions interface {
	HasPermissionTo(userID string, permission *model.Permission) bool
}

// Channels is the part of pluginapi.ChannelService the handler uses.
type Channels interface {
	Get(channelID string) (*model.Channel, error)
	GetByName(teamID, channelName string, includeDeleted bool) (*model.Channel, error)
}

// SMSStarter starts outbound SMS conversations.
type SMSStarter interface {
	Start(userID, channelID, did, remote, text string) (*kvstore.Conversation, error)
}

// Auditor writes audit records.
type Auditor interface {
	LogAuditRec(rec *model.AuditRecord)
}

// Deps are the handler's collaborators. Account and PluginURL are read on every call, so
// changed settings apply without reactivating the plugin.
type Deps struct {
	Users     Permissions
	Channels  Channels
	Store     kvstore.KVStore
	SMS       SMSStarter
	Audit     Auditor
	Account   func() (didww.AccountAPI, error)
	PluginURL func() string
}

type Handler struct {
	Deps
}

func NewHandler(deps Deps) *Handler {
	return &Handler{Deps: deps}
}

// Definition is the /didww command to register with the server.
func Definition() *model.Command {
	ac := model.NewAutocompleteData(Trigger, "[subcommand]", "DIDWW numbers, SMS and account")

	sms := model.NewAutocompleteData("sms", "<from-did> <to-number> <message>", "Send an SMS from a number mapped to this channel")
	sms.AddTextArgument("Your DIDWW number", "<from-did>", "")
	sms.AddTextArgument("Destination number", "<to-number>", "")
	sms.AddTextArgument("Message", "<message>", "")
	ac.AddCommand(sms)

	mapCmd := model.NewAutocompleteData("map", "<did> [~channel]", "Route a number's SMS and call notifications to a channel (admin)")
	mapCmd.AddTextArgument("DIDWW number", "<did>", "")
	mapCmd.AddTextArgument("Channel, defaults to this one", "[~channel]", "")
	ac.AddCommand(mapCmd)

	unmap := model.NewAutocompleteData("unmap", "<did>", "Stop routing a number to a channel (admin)")
	unmap.AddTextArgument("DIDWW number", "<did>", "")
	ac.AddCommand(unmap)

	ac.AddCommand(model.NewAutocompleteData("mappings", "", "List number → channel mappings (admin)"))
	ac.AddCommand(model.NewAutocompleteData("balance", "", "Show the account balance (admin)"))

	numbers := model.NewAutocompleteData("numbers", "[digits]", "List the account's numbers (admin)")
	numbers.AddTextArgument("Only numbers containing these digits", "[digits]", "")
	ac.AddCommand(numbers)

	ac.AddCommand(model.NewAutocompleteData("trunks", "", "List Voice IN trunks (admin)"))

	coverage := model.NewAutocompleteData("coverage", "<country-iso> [area]", "Search numbers available to buy (admin)")
	coverage.AddTextArgument("Two-letter country code, e.g. US", "<country-iso>", "")
	coverage.AddTextArgument("Area name, e.g. New York", "[area]", "")
	ac.AddCommand(coverage)

	buy := model.NewAutocompleteData("buy", "<sku-id>", "Buy a number, after confirmation (admin)")
	buy.AddTextArgument("SKU ID from /didww coverage", "<sku-id>", "")
	ac.AddCommand(buy)

	route := model.NewAutocompleteData("route", "<did> <trunk-id>", "Route a number's calls to a Voice IN trunk (admin)")
	route.AddTextArgument("DIDWW number", "<did>", "")
	route.AddTextArgument("Trunk ID from /didww trunks", "<trunk-id>", "")
	ac.AddCommand(route)

	ac.AddCommand(model.NewAutocompleteData("webhook-urls", "", "Show the URLs to configure in DIDWW (admin)"))
	ac.AddCommand(model.NewAutocompleteData("help", "", "Show help"))

	return &model.Command{
		Trigger:          Trigger,
		DisplayName:      "DIDWW",
		Description:      "DIDWW numbers, SMS and account",
		AutoComplete:     true,
		AutoCompleteDesc: "DIDWW numbers, SMS and account. Try /didww help",
		AutoCompleteHint: "[subcommand]",
		AutocompleteData: ac,
	}
}

const helpText = `##### /didww
* ` + "`/didww sms <from-did> <to-number> <message>`" + ` - send an SMS from a number mapped to this channel; replies arrive in the thread
* Reply in an SMS thread to answer by SMS

System admins:
* ` + "`/didww map <did> [~channel]`" + ` / ` + "`unmap <did>`" + ` / ` + "`mappings`" + ` - route a number's SMS and call notifications to a channel
* ` + "`/didww balance`" + `, ` + "`numbers [digits]`" + `, ` + "`trunks`" + ` - account overview
* ` + "`/didww coverage <country-iso> [area]`" + `, ` + "`buy <sku-id>`" + ` - find and buy numbers
* ` + "`/didww route <did> <trunk-id>`" + ` - route a number's calls to a Voice IN trunk
* ` + "`/didww webhook-urls`" + ` - URLs and header to configure in DIDWW`

// Handle executes /didww. Replies are ephemeral.
func (h *Handler) Handle(c *plugin.Context, args *model.CommandArgs) (*model.CommandResponse, error) {
	fields := strings.Fields(args.Command)
	if len(fields) < 2 || fields[1] == "help" {
		return ephemeral(helpText), nil
	}
	sub, params := fields[1], fields[2:]

	if sub == "sms" {
		return h.sms(args, params)
	}

	// Everything else reads or changes account-wide state.
	if !h.Users.HasPermissionTo(args.UserId, model.PermissionManageSystem) {
		if isStateChanging(sub) {
			h.auditDenied(c, args, sub)
		}
		return ephemeral("Only system admins can use `/didww " + sub + "`."), nil
	}

	switch sub {
	case "map":
		return h.mapNumber(c, args, params)
	case "unmap":
		return h.unmapNumber(c, args, params)
	case "mappings":
		return h.listMappings()
	case "balance":
		return h.balance()
	case "numbers":
		return h.numbers(params)
	case "trunks":
		return h.trunks()
	case "coverage":
		return h.coverage(args, params)
	case "buy":
		return h.buy(args, params)
	case "route":
		return h.route(c, args, params)
	case "webhook-urls":
		return h.webhookURLs(), nil
	default:
		return ephemeral(fmt.Sprintf("Unknown subcommand `%s`.\n\n%s", sub, helpText)), nil
	}
}

func isStateChanging(sub string) bool {
	switch sub {
	case "map", "unmap", "buy", "route":
		return true
	}
	return false
}

func (h *Handler) audit(c *plugin.Context, args *model.CommandArgs, sub string) *model.AuditRecord {
	return plugin.MakeAuditRecordWithContext("didww_"+sub, model.AuditStatusFail, c, args.UserId, "/"+Trigger+" "+sub)
}

func (h *Handler) auditDenied(c *plugin.Context, args *model.CommandArgs, sub string) {
	rec := h.audit(c, args, sub)
	rec.AddMeta("reason", "permission denied")
	h.Audit.LogAuditRec(rec)
}

func (h *Handler) sms(args *model.CommandArgs, params []string) (*model.CommandResponse, error) {
	if len(params) < 3 {
		return ephemeral("Usage: `/didww sms <from-did> <to-number> <message>`"), nil
	}
	// Keep the message as typed, including line breaks, by cutting it out of the raw command.
	text := afterFields(args.Command, 4)

	_, err := h.SMS.Start(args.UserId, args.ChannelId, params[0], params[1], text)
	switch {
	case err == nil:
		return ephemeral("SMS sent. Replies will appear in the conversation thread."), nil
	case errors.Is(err, sms.ErrNotAllowed):
		return ephemeral(fmt.Sprintf("%s isn't mapped to this channel. A system admin can map it with `/didww map`.", didww.FormatNumber(didww.NormalizeNumber(params[0])))), nil
	case errors.Is(err, sms.ErrInvalid):
		return ephemeral(fmt.Sprintf("Check the numbers (digits in international format) and keep the message under %d characters.", didww.MaxSMSLength)), nil
	case errors.Is(err, didww.ErrNotConfigured):
		return ephemeral("SMS sending isn't configured. Ask a system admin to set the SMS OUT credentials in the DIDWW plugin settings."), nil
	case errors.Is(err, didww.ErrInvalidEndpoint):
		return ephemeral(sms.InvalidEndpointMessage), nil
	case errors.Is(err, sms.ErrSentNotRecorded):
		return ephemeral("The SMS **was sent**, but it couldn't be recorded in a conversation thread. Don't send it again, or the recipient gets it twice."), nil
	case errors.Is(err, didww.ErrRejected):
		return ephemeral("DIDWW rejected the SMS. Check that the number can send SMS and that the SMS OUT trunk allows this server's IP."), nil
	case errors.Is(err, didww.ErrUnconfirmed):
		return ephemeral(sms.UnconfirmedMessage), nil
	default:
		return nil, err
	}
}

// afterFields returns s with its first n whitespace-separated fields removed.
func afterFields(s string, n int) string {
	s = strings.TrimSpace(s)
	for range n {
		i := strings.IndexFunc(s, isSpace)
		if i < 0 {
			return ""
		}
		s = strings.TrimLeftFunc(s[i:], isSpace)
	}
	return s
}

func isSpace(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' }

func parseNumber(raw string) (string, bool) {
	n := didww.NormalizeNumber(raw)
	return n, didww.IsValidNumber(n)
}

func (h *Handler) mapNumber(c *plugin.Context, args *model.CommandArgs, params []string) (*model.CommandResponse, error) {
	rec := h.audit(c, args, "map")
	defer h.Audit.LogAuditRec(rec)

	if len(params) < 1 || len(params) > 2 {
		return ephemeral("Usage: `/didww map <did> [~channel]`"), nil
	}
	number, ok := parseNumber(params[0])
	if !ok {
		return ephemeral("Enter the number in international format, e.g. `+12125551234`."), nil
	}

	channel, err := h.resolveChannel(args, params[1:])
	if err != nil {
		return ephemeral("Channel not found. Use `~channel-name` from this team."), nil
	}
	if channel.Type == model.ChannelTypeDirect || channel.Type == model.ChannelTypeGroup {
		return ephemeral("Map numbers to public or private channels, not direct messages."), nil
	}

	rec.AddMeta("number", number)
	rec.AddMeta("channel_id", channel.Id)
	if err := h.Store.SetChannelForNumber(number, channel.Id); err != nil {
		return nil, err
	}
	rec.Success()
	return ephemeral(fmt.Sprintf("SMS and call notifications for %s now go to ~%s.", didww.FormatNumber(number), channel.Name)), nil
}

func (h *Handler) resolveChannel(args *model.CommandArgs, params []string) (*model.Channel, error) {
	if len(params) == 0 {
		return h.Channels.Get(args.ChannelId)
	}
	name := strings.TrimPrefix(params[0], "~")
	if !model.IsValidChannelIdentifier(name) {
		return nil, errors.New("invalid channel name")
	}
	return h.Channels.GetByName(args.TeamId, name, false)
}

func (h *Handler) unmapNumber(c *plugin.Context, args *model.CommandArgs, params []string) (*model.CommandResponse, error) {
	rec := h.audit(c, args, "unmap")
	defer h.Audit.LogAuditRec(rec)

	if len(params) != 1 {
		return ephemeral("Usage: `/didww unmap <did>`"), nil
	}
	number, ok := parseNumber(params[0])
	if !ok {
		return ephemeral("Enter the number in international format, e.g. `+12125551234`."), nil
	}
	rec.AddMeta("number", number)
	if err := h.Store.DeleteChannelForNumber(number); err != nil {
		return nil, err
	}
	rec.Success()
	return ephemeral(fmt.Sprintf("%s is no longer mapped to a channel.", didww.FormatNumber(number))), nil
}

func (h *Handler) listMappings() (*model.CommandResponse, error) {
	mappings, err := h.Store.ListMappings()
	if err != nil {
		return nil, err
	}
	if len(mappings) == 0 {
		return ephemeral("No numbers are mapped. Use `/didww map <did> [~channel]`."), nil
	}
	numbers := make([]string, 0, len(mappings))
	for n := range mappings {
		numbers = append(numbers, n)
	}
	sort.Strings(numbers)

	var b strings.Builder
	b.WriteString("| Number | Channel |\n|---|---|\n")
	for _, n := range numbers {
		name := "(deleted channel)"
		if ch, err := h.Channels.Get(mappings[n]); err == nil {
			name = "~" + ch.Name
		}
		fmt.Fprintf(&b, "| %s | %s |\n", didww.FormatNumber(n), name)
	}
	return ephemeral(b.String()), nil
}

func (h *Handler) account() (didww.AccountAPI, context.Context, context.CancelFunc, *model.CommandResponse) {
	api, err := h.Account()
	if err != nil {
		return nil, nil, nil, ephemeral("The DIDWW API key isn't set. Add it in **System Console → Plugins → DIDWW**.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), apiTimeout)
	return api, ctx, cancel, nil
}

// apiError turns DIDWW API errors into a reply. DIDWW's own messages (for example
// "insufficient balance") are useful to the admin running the command, who already has access
// to the account.
func apiError(action string, err error) *model.CommandResponse {
	if errors.Is(err, didww.ErrNotFound) {
		return ephemeral(fmt.Sprintf("Couldn't %s: not found.", action))
	}
	return ephemeral(fmt.Sprintf("Couldn't %s: %s", action, err.Error()))
}

func (h *Handler) balance() (*model.CommandResponse, error) {
	api, ctx, cancel, resp := h.account()
	if resp != nil {
		return resp, nil
	}
	defer cancel()

	b, err := api.Balance(ctx)
	if err != nil {
		return apiError("get the balance", err), nil
	}
	return ephemeral(fmt.Sprintf("**DIDWW balance:** %s (balance %s, credit %s)", b.TotalBalance, b.Balance, b.Credit)), nil
}

func (h *Handler) numbers(params []string) (*model.CommandResponse, error) {
	digits := ""
	if len(params) > 0 {
		// Joined, so a number typed with spaces, as in "+1 212", still filters.
		digits = didww.NormalizeNumber(strings.Join(params, ""))
		if digits == "" || len(digits) > 15 {
			return ephemeral("Filter by digits, e.g. `/didww numbers 1212`."), nil
		}
	}

	api, ctx, cancel, resp := h.account()
	if resp != nil {
		return resp, nil
	}
	defer cancel()

	dids, more, err := api.ListDIDs(ctx, digits, listLimit)
	if err != nil {
		return apiError("list numbers", err), nil
	}
	if len(dids) == 0 {
		return ephemeral("No numbers found."), nil
	}

	var b strings.Builder
	b.WriteString("| Number | Status | Channels | Voice trunk | Description |\n|---|---|---|---|---|\n")
	for _, d := range dids {
		status := "active"
		switch {
		case d.Terminated:
			status = "terminated"
		case d.Blocked:
			status = "blocked"
		case d.AwaitingReg:
			status = "awaiting registration"
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %s | %s |\n", didww.FormatNumber(d.Number), status, d.ChannelCount, cell(d.VoiceTrunk), cell(d.Description))
	}
	if more {
		b.WriteString("\nThere may be more. Narrow the list with `/didww numbers <digits>`.")
	}
	return ephemeral(b.String()), nil
}

// cell keeps text from the API from breaking a markdown table.
func cell(s string) string {
	if s == "" {
		return "-"
	}
	s = strings.NewReplacer("|", "\\|", "\n", " ", "\r", " ").Replace(s)
	return sms.NeutralizeMentions(s)
}

func (h *Handler) trunks() (*model.CommandResponse, error) {
	api, ctx, cancel, resp := h.account()
	if resp != nil {
		return resp, nil
	}
	defer cancel()

	trunks, err := api.ListVoiceTrunks(ctx, listLimit)
	if err != nil {
		return apiError("list trunks", err), nil
	}
	if len(trunks) == 0 {
		return ephemeral("No Voice IN trunks found."), nil
	}
	var b strings.Builder
	b.WriteString("| Name | Trunk ID |\n|---|---|\n")
	for _, t := range trunks {
		fmt.Fprintf(&b, "| %s | `%s` |\n", cell(t.Name), t.ID)
	}
	return ephemeral(b.String()), nil
}

func (h *Handler) coverage(args *model.CommandArgs, params []string) (*model.CommandResponse, error) {
	if len(params) < 1 || !isoPattern.MatchString(params[0]) {
		return ephemeral("Usage: `/didww coverage <country-iso> [area]`, e.g. `/didww coverage US New York`."), nil
	}
	area := strings.Join(params[1:], " ")
	if len(area) > 100 {
		return ephemeral("The area name is too long."), nil
	}

	api, ctx, cancel, resp := h.account()
	if resp != nil {
		return resp, nil
	}
	defer cancel()

	groups, err := api.Coverage(ctx, params[0], area, coverageLimit)
	if err != nil {
		return apiError("search coverage", err), nil
	}
	if len(groups) == 0 {
		return ephemeral("No numbers available for that search."), nil
	}

	var b strings.Builder
	offers := map[string]kvstore.Offer{}
	b.WriteString("| Area | Prefix | Features | SKU ID | Setup | Monthly | Channels |\n|---|---|---|---|---|---|---|\n")
	for _, g := range groups {
		for _, s := range g.SKUs {
			offers[s.ID] = kvstore.Offer{AreaName: g.AreaName, Prefix: g.Prefix, SetupPrice: s.SetupPrice, MonthlyPrice: s.MonthlyPrice, ChannelsIncluded: s.ChannelsIncluded}
			fmt.Fprintf(&b, "| %s | %s | %s | `%s` | %s | %s | %d |\n",
				cell(g.AreaName), cell(g.Prefix), cell(describeFeatures(g.Features)), s.ID, s.SetupPrice, s.MonthlyPrice, s.ChannelsIncluded)
		}
	}
	b.WriteString("\nBuy one with `/didww buy <sku-id>`. SKUs with 0 channels need capacity before they can take calls.")
	// Remembered so that /didww buy can show what the SKU is. The search still succeeded if
	// this fails; buy then asks without the details.
	_ = h.Store.SaveOffers(args.UserId, offers)
	return ephemeral(b.String()), nil
}

// describeFeatures turns DID group feature codes into readable text, e.g.
// "voice in/out, SMS in, SMS out (P2P, A2P)". API 2026-04-16 replaced sms_out
// with p2p and a2p, so outbound SMS is shown whenever either is present.
// Unknown codes are kept as they are, after the known ones.
func describeFeatures(features []string) string {
	has := make(map[string]bool, len(features))
	for _, f := range features {
		has[f] = true
	}
	var parts []string
	add := func(s string) { parts = append(parts, s) }

	switch {
	case has["voice_in"] && has["voice_out"]:
		add("voice in/out")
	case has["voice_in"]:
		add("voice in")
	case has["voice_out"]:
		add("voice out")
	}
	if has["t38"] {
		add("fax (T.38)")
	}
	if has["sms_in"] {
		add("SMS in")
	}
	var out []string
	for _, f := range []string{"p2p", "a2p"} {
		if has[f] {
			out = append(out, strings.ToUpper(f))
		}
	}
	if len(out) > 0 {
		add("SMS out (" + strings.Join(out, ", ") + ")")
	}
	if has["emergency"] {
		add("emergency")
	}
	if has["cnam_out"] {
		add("caller name (CNAM)")
	}

	known := map[string]bool{"voice_in": true, "voice_out": true, "t38": true, "sms_in": true, "p2p": true, "a2p": true, "emergency": true, "cnam_out": true}
	for _, f := range features {
		if !known[f] {
			add(f)
		}
	}
	return strings.Join(parts, ", ")
}

func (h *Handler) buy(args *model.CommandArgs, params []string) (*model.CommandResponse, error) {
	if len(params) != 1 || !uuidPattern.MatchString(params[0]) {
		return ephemeral("Usage: `/didww buy <sku-id>`. Find SKU IDs with `/didww coverage`."), nil
	}
	if _, err := h.Account(); err != nil {
		return ephemeral("The DIDWW API key isn't set. Add it in **System Console → Plugins → DIDWW**."), nil
	}

	token := model.NewId()
	if err := h.Store.SavePendingBuy(token, &kvstore.PendingBuy{UserID: args.UserId, SKUID: params[0]}); err != nil {
		return nil, err
	}

	// A relative /plugins/... URL makes the server call the plugin in-process with the
	// clicking user's Mattermost-User-ID. An absolute URL is fetched over HTTP without
	// a session, so /api/v1 rejects it and the user sees "Action Integration error".
	url := relativePluginURL(h.PluginURL()) + "/api/v1/actions/buy"
	attachment := &model.MessageAttachment{
		Text: buyPrompt(params[0], h.offer(args.UserId, params[0])),
		Actions: []*model.PostAction{
			{
				Id: "confirm", Type: model.PostActionTypeButton, Name: "Buy", Style: "danger",
				Integration: &model.PostActionIntegration{URL: url, Context: map[string]any{"token": token, "action": "confirm"}},
			},
			{
				Id: "cancel", Type: model.PostActionTypeButton, Name: "Cancel",
				Integration: &model.PostActionIntegration{URL: url, Context: map[string]any{"token": token, "action": "cancel"}},
			},
		},
	}
	// Attachments must go in the Attachments field: the server drops an ephemeral
	// response that has no Text and no Attachments, even if Props carries them.
	return &model.CommandResponse{
		ResponseType: model.CommandResponseTypeEphemeral,
		Attachments:  []*model.MessageAttachment{attachment},
	}, nil
}

// offer returns what /didww coverage last showed userID about a SKU, or nil.
func (h *Handler) offer(userID, skuID string) *kvstore.Offer {
	offer, err := h.Store.GetOffer(userID, skuID)
	if err != nil {
		return nil
	}
	return offer
}

// buyPrompt asks for confirmation, with the area and prices when the admin looked the SKU up
// with /didww coverage in the last hour.
func buyPrompt(skuID string, offer *kvstore.Offer) string {
	if offer == nil {
		return fmt.Sprintf("Buy one number with SKU `%s`? The setup and first monthly price are charged to the DIDWW balance. "+
			"To see the area and prices first, find the SKU with `/didww coverage`.", skuID)
	}
	channels := "no channels included"
	if offer.ChannelsIncluded > 0 {
		channels = fmt.Sprintf("%d channels included", offer.ChannelsIncluded)
	}
	return fmt.Sprintf("Buy one number in **%s** (prefix %s, %s)?\nSetup **%s** and the first month **%s**, in USD, are charged to the DIDWW balance.\nSKU `%s`",
		cell(offer.AreaName), cell(offer.Prefix), channels, cell(offer.SetupPrice), cell(offer.MonthlyPrice), skuID)
}

// relativePluginURL strips the scheme, host and any Site URL subpath from the plugin's
// absolute URL, leaving "/plugins/<id>".
func relativePluginURL(abs string) string {
	if i := strings.LastIndex(abs, "/plugins/"); i >= 0 {
		return abs[i:]
	}
	return abs
}

// ConfirmBuy completes or cancels a purchase started with /didww buy. userID comes from the
// authenticated request; the token must belong to that user, and the user must still be a
// system admin.
func (h *Handler) ConfirmBuy(c *plugin.Context, userID, token, action string) string {
	rec := plugin.MakeAuditRecordWithContext("didww_buy", model.AuditStatusFail, c, userID, "/api/v1/actions/buy")
	defer h.Audit.LogAuditRec(rec)

	if !h.Users.HasPermissionTo(userID, model.PermissionManageSystem) {
		rec.AddMeta("reason", "permission denied")
		return "Only system admins can buy numbers."
	}
	if !model.IsValidId(token) {
		return "This purchase request is invalid."
	}
	pending, err := h.Store.TakePendingBuy(token)
	if err != nil {
		return "Something went wrong. Try `/didww buy` again."
	}
	if pending == nil || pending.UserID != userID {
		return "This purchase request expired or was already handled. Run `/didww buy` again."
	}
	rec.AddMeta("sku_id", pending.SKUID)
	if action != "confirm" {
		rec.AddMeta("reason", "cancelled")
		return "Purchase cancelled."
	}

	api, err := h.Account()
	if err != nil {
		return "The DIDWW API key isn't set."
	}
	ctx, cancel := context.WithTimeout(context.Background(), apiTimeout)
	defer cancel()
	order, err := api.BuySKU(ctx, pending.SKUID)
	if errors.Is(err, didww.ErrOrderUnconfirmed) {
		rec.AddMeta("reason", "unconfirmed")
		return "DIDWW didn't answer in time: the order **may or may not** have been placed. Check Orders in the DIDWW portal, or `/didww numbers`, before buying again."
	}
	if err != nil {
		return apiError("buy the number", err).Text
	}
	rec.AddMeta("order_id", order.ID)
	rec.Success()
	return fmt.Sprintf("Order **%s** placed: status %s, amount %s. The number appears in `/didww numbers` once the order completes.", order.Reference, order.Status, order.Amount)
}

func (h *Handler) route(c *plugin.Context, args *model.CommandArgs, params []string) (*model.CommandResponse, error) {
	rec := h.audit(c, args, "route")
	defer h.Audit.LogAuditRec(rec)

	if len(params) != 2 || !uuidPattern.MatchString(params[1]) {
		return ephemeral("Usage: `/didww route <did> <trunk-id>`. Find trunk IDs with `/didww trunks`."), nil
	}
	number, ok := parseNumber(params[0])
	if !ok {
		return ephemeral("Enter the number in international format, e.g. `+12125551234`."), nil
	}
	rec.AddMeta("number", number)
	rec.AddMeta("trunk_id", params[1])

	api, ctx, cancel, resp := h.account()
	if resp != nil {
		return resp, nil
	}
	defer cancel()

	if err := api.AssignVoiceTrunk(ctx, number, params[1]); err != nil {
		return apiError("route the number", err), nil
	}
	rec.Success()
	return ephemeral(fmt.Sprintf("Calls to %s now go to trunk `%s`.", didww.FormatNumber(number), params[1])), nil
}

func (h *Handler) webhookURLs() *model.CommandResponse {
	base := h.PluginURL()
	return ephemeral(fmt.Sprintf(`##### DIDWW webhook configuration
Send the plugin's **Webhook secret** (System Console → Plugins → DIDWW) in an `+"`X-Webhook-Secret`"+` header on every webhook.

* **SMS HTTP IN trunk:** method POST, body type JSON, Request URL `+"`%[1]s/webhook/sms`"+`, body:
`+"```"+`
{"SMS_UUID":"{SMS_UUID}","SMS_SRC_ADDR":"{SMS_SRC_ADDR}","SMS_DST_ADDR":"{SMS_DST_ADDR}","SMS_TEXT_BASE64_ENCODED":"{SMS_TEXT_BASE64_ENCODED}"}
`+"```"+`
* **Voice IN Call Events** (enabled by DIDWW support): endpoint `+"`%[1]s/webhook/call-events`"+`
* **Voice IN CDR streaming** (alternative to call events): endpoint `+"`%[1]s/webhook/cdr`", base))
}

func ephemeral(text string) *model.CommandResponse {
	return &model.CommandResponse{
		ResponseType: model.CommandResponseTypeEphemeral,
		Text:         text,
	}
}
