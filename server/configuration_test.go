package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

type configurationAPI struct {
	plugin.API
	settings configuration
	server   *model.Config
}

func (a *configurationAPI) LoadPluginConfiguration(target any) error {
	data, err := json.Marshal(a.settings)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func (a *configurationAPI) GetConfig() *model.Config { return a.server }

func TestActivationRequiresExplicitConfiguration(t *testing.T) {
	p := &Plugin{}
	p.API = &configurationAPI{}
	if err := p.OnActivate(); err == nil {
		t.Fatal("an unconfigured plugin started sharing")
	}
	if p.engine != nil || p.stop != nil {
		t.Fatal("activation created a worker before configuration was validated")
	}
}

func TestConfigurationValidation(t *testing.T) {
	serverURL := "https://chat.example.com"
	server := &model.Config{ServiceSettings: model.ServiceSettings{SiteURL: &serverURL}}
	valid := configuration{SiteURL: serverURL, TeamName: "workspace", TargetUsername: "recipient"}
	tests := []struct {
		name   string
		modify func(*configuration)
		server *model.Config
		ok     bool
	}{
		{name: "explicit scope", server: server, ok: true},
		{name: "normalized scope", server: server, ok: true, modify: func(c *configuration) {
			c.SiteURL += "/ "
			c.TeamName = " workspace "
			c.TargetUsername = " recipient "
		}},
		{name: "server unavailable"},
		{name: "server URL unset", server: &model.Config{}},
		{name: "server mismatch", server: server, modify: func(c *configuration) { c.SiteURL = "https://other.example.com" }},
		{name: "missing URL", server: server, modify: func(c *configuration) { c.SiteURL = "" }},
		{name: "invalid URL", server: server, modify: func(c *configuration) { c.SiteURL = "://bad" }},
		{name: "URL credentials", server: server, modify: func(c *configuration) { c.SiteURL = "https://user:examplepassword@chat.example.com" }},
		{name: "URL query", server: server, modify: func(c *configuration) { c.SiteURL += "?test=1" }},
		{name: "URL fragment", server: server, modify: func(c *configuration) { c.SiteURL += "#test" }},
		{name: "URL scheme", server: server, modify: func(c *configuration) { c.SiteURL = "file:///tmp/example" }},
		{name: "missing team", server: server, modify: func(c *configuration) { c.TeamName = " " }},
		{name: "missing account", server: server, modify: func(c *configuration) { c.TargetUsername = " " }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			settings := valid
			if test.modify != nil {
				test.modify(&settings)
			}
			p := &Plugin{}
			p.API = &configurationAPI{settings: settings, server: test.server}
			result, err := p.loadConfiguration()
			if (err == nil) != test.ok {
				t.Fatalf("unexpected validation result: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "examplepassword") {
				t.Fatal("configuration error exposed URL credentials")
			}
			if test.ok && result != valid {
				t.Fatal("configuration was not normalized or unexpected defaults were applied")
			}
		})
	}
}

func TestConfiguredScopeCannotChangeAfterActivation(t *testing.T) {
	serverURL := "https://chat.example.com"
	settings := configuration{SiteURL: serverURL, TeamName: "workspace", TargetUsername: "recipient"}
	p := &Plugin{config: settings, engine: &engine{}}
	settings.TargetUsername = "anotherrecipient"
	p.API = &configurationAPI{settings: settings, server: &model.Config{ServiceSettings: model.ServiceSettings{SiteURL: &serverURL}}}
	if err := p.OnConfigurationChange(); err == nil {
		t.Fatal("an active scope was changed")
	}
	if p.config.TargetUsername != "recipient" {
		t.Fatal("the rejected scope replaced the active configuration")
	}
}

func TestGitHubWithoutExplicitReuseDoesNotAdoptExistingChannel(t *testing.T) {
	e, api, bot, _ := fixture(t)
	e.config.GitHubChannel = ""
	bot.Username = "github"
	old := &model.Channel{Id: model.NewId(), TeamId: api.team.Id, Name: monitorName(bot.Username, bot.UserId), Type: model.ChannelTypeOpen}
	api.channels[old.Id] = old
	monitor, err := e.ensureMonitor(bot)
	if err != nil {
		t.Fatal(err)
	}
	if monitor.Id == old.Id || !strings.Contains(monitor.Name, bot.UserId[:8]) {
		t.Fatal("an unrelated channel was adopted without explicit reuse configuration")
	}
}
