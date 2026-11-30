package main

import (
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin/plugintest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// warnAPI counts warnings; plugintest.API can't match LogWarn's variadic fields.
type warnAPI struct {
	*plugintest.API
	warns int
}

func (a *warnAPI) LogWarn(string, ...any) { a.warns++ }

func TestOnConfigurationChange(t *testing.T) {
	load := func(t *testing.T, loaded configuration) (*Plugin, *warnAPI) {
		t.Helper()
		api := &warnAPI{API: &plugintest.API{}}
		api.On("LoadPluginConfiguration", mock.Anything).Run(func(args mock.Arguments) {
			*args.Get(0).(*configuration) = loaded
		}).Return(nil)
		api.On("GetConfig").Return(&model.Config{}).Maybe()
		p := &Plugin{}
		p.SetAPI(api)
		require.NoError(t, p.OnConfigurationChange())
		return p, api
	}

	t.Run("applies valid settings quietly", func(t *testing.T) {
		p, api := load(t, configuration{SMSOutEndpoint: "https://eu.sms-out.didww.com", WebhookSecret: "new-secret"})
		assert.Equal(t, "new-secret", p.getConfiguration().WebhookSecret)
		assert.Zero(t, api.warns)
	})

	t.Run("a bad SMS OUT endpoint doesn't hold back the other settings", func(t *testing.T) {
		p, api := load(t, configuration{APIKey: "new-key", SMSOutEndpoint: "https://evil.example.com", WebhookSecret: "new-secret"})
		cfg := p.getConfiguration()
		assert.Equal(t, "new-secret", cfg.WebhookSecret)
		assert.Equal(t, "new-key", cfg.APIKey)
		assert.Equal(t, 1, api.warns)
	})
}
