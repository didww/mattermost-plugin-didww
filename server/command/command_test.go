package command

import (
	"context"
	"errors"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/didww/mattermost-plugin-didww/server/didww"
	"github.com/didww/mattermost-plugin-didww/server/sms"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore/kvstoretest"
	"github.com/didww/mattermost-plugin-didww/server/testutil"
)

const skuID = "cb17c069-098e-4be1-a7eb-eb4529e8c5f5"

type fakeChannels struct {
	byID map[string]*model.Channel
}

func (f *fakeChannels) Get(id string) (*model.Channel, error) {
	if ch, ok := f.byID[id]; ok {
		return ch, nil
	}
	return nil, errors.New("not found")
}

func (f *fakeChannels) GetByName(teamID, name string, _ bool) (*model.Channel, error) {
	for _, ch := range f.byID {
		if ch.TeamId == teamID && ch.Name == name {
			return ch, nil
		}
	}
	return nil, errors.New("not found")
}

type fakeAudit struct{ recs []*model.AuditRecord }

func (f *fakeAudit) LogAuditRec(rec *model.AuditRecord) { f.recs = append(f.recs, rec) }

type fakeSMS struct {
	err  error
	text string
}

func (f *fakeSMS) Start(_, _, _, _, text string) (*kvstore.Conversation, error) {
	f.text = text
	return &kvstore.Conversation{}, f.err
}

type fakeAccount struct {
	didww.AccountAPI
	bought []string
}

func (f *fakeAccount) Balance(context.Context) (*didww.Balance, error) {
	return &didww.Balance{TotalBalance: "42.00", Balance: "40.00", Credit: "2.00"}, nil
}

func (f *fakeAccount) BuySKU(_ context.Context, sku string) (*didww.Order, error) {
	f.bought = append(f.bought, sku)
	return &didww.Order{ID: "o1", Reference: "REF-1", Status: "completed", Amount: "1.00"}, nil
}

type env struct {
	h        *Handler
	users    *testutil.Users
	store    *kvstoretest.Mem
	audit    *fakeAudit
	sms      *fakeSMS
	account  *fakeAccount
	admin    string
	user     string
	teamID   string
	channel  *model.Channel
	sales    *model.Channel
	noAPIKey bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{users: testutil.NewUsers(), store: kvstoretest.New(), audit: &fakeAudit{}, sms: &fakeSMS{}, account: &fakeAccount{}, teamID: model.NewId()}
	e.admin = e.users.Add("admin", false, true)
	e.user = e.users.Add("alice", false, false)
	e.channel = &model.Channel{Id: model.NewId(), TeamId: e.teamID, Name: "town-square", Type: model.ChannelTypeOpen}
	e.sales = &model.Channel{Id: model.NewId(), TeamId: e.teamID, Name: "sales", Type: model.ChannelTypePrivate}
	e.h = NewHandler(Deps{
		Users:    e.users,
		Channels: &fakeChannels{byID: map[string]*model.Channel{e.channel.Id: e.channel, e.sales.Id: e.sales}},
		Store:    e.store,
		SMS:      e.sms,
		Audit:    e.audit,
		Account: func() (didww.AccountAPI, error) {
			if e.noAPIKey {
				return nil, didww.ErrNotConfigured
			}
			return e.account, nil
		},
		PluginURL: func() string { return "https://mm.example.com/plugins/com.didww.mattermost-plugin-didww" },
	})
	return e
}

func (e *env) run(t *testing.T, userID, command string) string {
	t.Helper()
	resp, err := e.h.Handle(&plugin.Context{}, &model.CommandArgs{UserId: userID, ChannelId: e.channel.Id, TeamId: e.teamID, Command: command})
	require.NoError(t, err)
	require.Equal(t, model.CommandResponseTypeEphemeral, resp.ResponseType)
	return resp.Text
}

func TestAdminSubcommandsRequireSystemAdmin(t *testing.T) {
	e := newEnv(t)
	for _, cmd := range []string{"map +12125551234", "unmap +12125551234", "mappings", "balance", "numbers", "trunks", "coverage US", "buy " + skuID, "route +12125551234 " + skuID, "webhook-urls"} {
		assert.Contains(t, e.run(t, e.user, "/didww "+cmd), "Only system admins", cmd)
	}
	assert.Empty(t, e.store.Mappings)
	assert.Empty(t, e.store.Buys)
	// Denied state changes are audited.
	assert.Len(t, e.audit.recs, 4)
	for _, rec := range e.audit.recs {
		assert.Equal(t, model.AuditStatusFail, rec.Status)
	}
}

func TestMap(t *testing.T) {
	e := newEnv(t)

	assert.Contains(t, e.run(t, e.admin, "/didww map +1 (212) 555-1234"), "Usage")
	assert.Contains(t, e.run(t, e.admin, "/didww map +1-212-555-1234"), "~town-square")
	assert.Equal(t, e.channel.Id, e.store.Mappings["12125551234"])

	assert.Contains(t, e.run(t, e.admin, "/didww map 12125551234 ~sales"), "~sales")
	assert.Equal(t, e.sales.Id, e.store.Mappings["12125551234"])

	assert.Contains(t, e.run(t, e.admin, "/didww map 12125551234 ~nope"), "Channel not found")
	assert.Contains(t, e.run(t, e.admin, "/didww map 12"), "international format")

	assert.Contains(t, e.run(t, e.admin, "/didww mappings"), "~sales")

	assert.Contains(t, e.run(t, e.admin, "/didww unmap 12125551234"), "no longer mapped")
	assert.Empty(t, e.store.Mappings)

	var succeeded int
	for _, rec := range e.audit.recs {
		if rec.Status == model.AuditStatusSuccess {
			succeeded++
		}
	}
	assert.Equal(t, 3, succeeded)
}

func TestSMS(t *testing.T) {
	e := newEnv(t)
	assert.Contains(t, e.run(t, e.user, "/didww sms 12125551234 15551234567  Hello\nthere"), "SMS sent")
	assert.Equal(t, "Hello\nthere", e.sms.text)

	e.sms.err = sms.ErrNotAllowed
	assert.Contains(t, e.run(t, e.user, "/didww sms 12125551234 15551234567 Hi"), "isn't mapped to this channel")

	e.sms.err = didww.ErrNotConfigured
	assert.Contains(t, e.run(t, e.user, "/didww sms 12125551234 15551234567 Hi"), "isn't configured")

	e.sms.err = didww.ErrInvalidEndpoint
	assert.Equal(t, sms.InvalidEndpointMessage, e.run(t, e.user, "/didww sms 12125551234 15551234567 Hi"))

	e.sms.err = sms.ErrSentNotRecorded
	reply := e.run(t, e.user, "/didww sms 12125551234 15551234567 Hi")
	assert.Contains(t, reply, "was sent")
	assert.Contains(t, reply, "Don't send it again")

	assert.Contains(t, e.run(t, e.user, "/didww sms 12125551234"), "Usage")
}

func TestBalance(t *testing.T) {
	e := newEnv(t)
	assert.Contains(t, e.run(t, e.admin, "/didww balance"), "42.00")

	e.noAPIKey = true
	assert.Contains(t, e.run(t, e.admin, "/didww balance"), "API key isn't set")
}

func startBuy(t *testing.T, e *env) string {
	t.Helper()
	resp, err := e.h.Handle(&plugin.Context{}, &model.CommandArgs{UserId: e.admin, ChannelId: e.channel.Id, Command: "/didww buy " + skuID})
	require.NoError(t, err)
	require.Len(t, resp.Attachments, 1, "the server only shows an ephemeral response with Text or Attachments")
	require.Len(t, resp.Attachments[0].Actions, 2)
	assert.Equal(t, "/plugins/com.didww.mattermost-plugin-didww/api/v1/actions/buy", resp.Attachments[0].Actions[0].Integration.URL,
		"a relative URL makes the server call the plugin in-process with the user's session")
	return resp.Attachments[0].Actions[0].Integration.Context["token"].(string)
}

func TestBuy(t *testing.T) {
	t.Run("rejects malformed SKUs", func(t *testing.T) {
		e := newEnv(t)
		assert.Contains(t, e.run(t, e.admin, "/didww buy not-a-sku"), "Usage")
	})

	t.Run("confirm buys once", func(t *testing.T) {
		e := newEnv(t)
		token := startBuy(t, e)
		assert.Contains(t, e.h.ConfirmBuy(&plugin.Context{}, e.admin, token, "confirm"), "REF-1")
		assert.Equal(t, []string{skuID}, e.account.bought)

		assert.Contains(t, e.h.ConfirmBuy(&plugin.Context{}, e.admin, token, "confirm"), "expired or was already handled")
		assert.Len(t, e.account.bought, 1)
	})

	t.Run("cancel", func(t *testing.T) {
		e := newEnv(t)
		token := startBuy(t, e)
		assert.Contains(t, e.h.ConfirmBuy(&plugin.Context{}, e.admin, token, "cancel"), "cancelled")
		assert.Empty(t, e.account.bought)
	})

	t.Run("another user can't confirm", func(t *testing.T) {
		e := newEnv(t)
		token := startBuy(t, e)
		assert.Contains(t, e.h.ConfirmBuy(&plugin.Context{}, e.user, token, "confirm"), "Only system admins")

		otherAdmin := e.users.Add("admin2", false, true)
		assert.Contains(t, e.h.ConfirmBuy(&plugin.Context{}, otherAdmin, token, "confirm"), "expired")
		assert.Empty(t, e.account.bought)
	})
}

func TestAfterFields(t *testing.T) {
	assert.Equal(t, "hello  world", afterFields("/didww sms 1 2 hello  world", 4))
	assert.Equal(t, "", afterFields("/didww sms 1 2", 4))
}

func TestDescribeFeatures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []string
		want     string
	}{
		{
			"full US local group",
			[]string{"voice_in", "voice_out", "t38", "sms_in", "p2p", "a2p", "emergency", "cnam_out"},
			"voice in/out, fax (T.38), SMS in, SMS out (P2P, A2P), emergency, caller name (CNAM)",
		},
		{"inbound only", []string{"voice_in", "sms_in"}, "voice in, SMS in"},
		{"one outbound SMS kind", []string{"sms_in", "a2p"}, "SMS in, SMS out (A2P)"},
		{"unknown codes kept", []string{"voice_out", "sms_out", "new_thing"}, "voice out, sms_out, new_thing"},
		{"none", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, describeFeatures(tc.features))
		})
	}
}
