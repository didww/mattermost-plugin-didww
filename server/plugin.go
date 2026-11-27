package main

import (
	"net/http"
	"strings"
	"sync"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginapi"
	"github.com/pkg/errors"

	"github.com/didww/mattermost-plugin-didww/server/api"
	"github.com/didww/mattermost-plugin-didww/server/calls"
	"github.com/didww/mattermost-plugin-didww/server/command"
	"github.com/didww/mattermost-plugin-didww/server/didww"
	"github.com/didww/mattermost-plugin-didww/server/sms"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
)

// Plugin implements the interface expected by the Mattermost server to communicate between the server and plugin processes.
type Plugin struct {
	plugin.MattermostPlugin

	client  *pluginapi.Client
	kvstore kvstore.KVStore

	// botUserID is the "didww" bot that posts SMS and call notifications.
	botUserID string

	sms         *sms.Service
	calls       *calls.Service
	commands    *command.Handler
	httpHandler *api.Handler

	// configurationLock synchronizes access to the configuration.
	configurationLock sync.RWMutex

	// configuration is the active plugin configuration. Consult getConfiguration and
	// setConfiguration for usage.
	configuration *configuration
}

// OnActivate is invoked when the plugin is activated. If an error is returned, the plugin will be deactivated.
func (p *Plugin) OnActivate() error {
	p.client = pluginapi.NewClient(p.API, p.Driver)
	p.kvstore = kvstore.NewKVStore(p.client, p.API)

	botUserID, err := p.client.Bot.EnsureBot(&model.Bot{
		Username:    "didww",
		DisplayName: "DIDWW",
		Description: "Posts SMS conversations and call notifications from DIDWW.",
	}, pluginapi.ProfileImagePath("assets/profile.png"))
	if err != nil {
		return errors.Wrap(err, "failed to ensure the didww bot")
	}
	p.botUserID = botUserID
	botID := func() string { return p.botUserID }

	p.sms = sms.NewService(&p.client.Post, &p.client.User, p.kvstore, &p.client.Log, p.smsSender, botID)
	p.calls = calls.NewService(&p.client.Post, p.kvstore, botID)
	p.commands = command.NewHandler(command.Deps{
		Users:     &p.client.User,
		Channels:  &p.client.Channel,
		Store:     p.kvstore,
		SMS:       p.sms,
		Audit:     p.API,
		Account:   p.accountAPI,
		PluginURL: p.pluginURL,
	})
	p.httpHandler = api.NewHandler(p.API, p.sms, p.calls, p.commands, func() string { return p.getConfiguration().WebhookSecret })

	if err := p.client.SlashCommand.Register(command.Definition()); err != nil {
		return errors.Wrapf(err, "failed to register /%s", command.Trigger)
	}
	return nil
}

// accountAPI builds a DIDWW API client from the current settings. The SDK client is cheap to
// create, and building it per call means a changed key applies immediately.
func (p *Plugin) accountAPI() (didww.AccountAPI, error) {
	cfg := p.getConfiguration()
	return didww.NewAccountAPI(cfg.APIKey, cfg.Environment)
}

func (p *Plugin) smsSender() (didww.SMSSender, error) {
	cfg := p.getConfiguration()
	return didww.NewSMSSender(cfg.SMSOutEndpoint, cfg.SMSOutUsername, cfg.SMSOutPassword, p.developerMode())
}

func (p *Plugin) pluginURL() string {
	siteURL := ""
	if cfg := p.API.GetConfig(); cfg != nil && cfg.ServiceSettings.SiteURL != nil {
		siteURL = *cfg.ServiceSettings.SiteURL
	}
	return strings.TrimRight(siteURL, "/") + "/plugins/" + manifest.Id
}

// ServeHTTP is invoked for requests to /plugins/{plugin_id}.
func (p *Plugin) ServeHTTP(c *plugin.Context, w http.ResponseWriter, r *http.Request) {
	p.httpHandler.ServeHTTP(c, w, r)
}

// ExecuteCommand runs /didww.
func (p *Plugin) ExecuteCommand(c *plugin.Context, args *model.CommandArgs) (*model.CommandResponse, *model.AppError) {
	response, err := p.commands.Handle(c, args)
	if err != nil {
		p.client.Log.Error("Failed to execute /didww", "err", err.Error())
		return nil, model.NewAppError("ExecuteCommand", "plugin.command.execute_command.app_error", nil, "", http.StatusInternalServerError)
	}
	return response, nil
}

// MessageHasBeenPosted sends replies in SMS conversation threads by SMS. It runs after the post
// is saved, so the network call doesn't delay the user.
func (p *Plugin) MessageHasBeenPosted(_ *plugin.Context, post *model.Post) {
	p.sms.HandlePosted(post)
}

// See https://developers.mattermost.com/extend/plugins/server/reference/
