package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

const pluginID = "io.github.thehalvo.botmonitors"

var pluginVersion = "development"

const sourceProp = "bot_monitor_source"

type configuration struct {
	SiteURL        string
	TeamName       string
	TargetUsername string
	GitHubChannel  string
	IncludeHistory bool
}

type binding struct {
	TeamID   string        `json:"team_id"`
	TargetID string        `json:"target_id"`
	Cutoff   int64         `json:"cutoff"`
	Config   configuration `json:"config"`
}

type health struct {
	Phase         string           `json:"phase"`
	Version       string           `json:"version"`
	Ready         bool             `json:"ready"`
	LastSuccess   int64            `json:"last_success"`
	Error         string           `json:"error,omitempty"`
	BotCount      int              `json:"bot_count"`
	MemberCount   int              `json:"member_count"`
	ChannelIDs    []string         `json:"channel_ids"`
	Monitors      []monitorBinding `json:"monitors"`
	HistoryCutoff int64            `json:"history_cutoff"`
}

type Plugin struct {
	plugin.MattermostPlugin
	mu     sync.RWMutex
	config configuration
	engine *engine
	wake   chan struct{}
	stop   chan struct{}
	done   chan struct{}
	status health
}

func (p *Plugin) loadConfiguration() (configuration, error) {
	c := configuration{}
	if err := p.API.LoadPluginConfiguration(&c); err != nil {
		return c, fmt.Errorf("load settings: %w", err)
	}
	c.SiteURL = strings.TrimRight(strings.TrimSpace(c.SiteURL), "/")
	c.TeamName = strings.TrimSpace(c.TeamName)
	c.TargetUsername = strings.TrimSpace(c.TargetUsername)
	c.GitHubChannel = strings.TrimSpace(c.GitHubChannel)
	parsed, err := url.Parse(c.SiteURL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return c, fmt.Errorf("configure a valid server URL without credentials, query parameters or a fragment before enabling")
	}
	server := p.API.GetConfig()
	if server == nil || server.ServiceSettings.SiteURL == nil || strings.TrimRight(strings.TrimSpace(*server.ServiceSettings.SiteURL), "/") != c.SiteURL {
		return c, fmt.Errorf("configured server URL does not match this server")
	}
	if c.TeamName == "" || c.TargetUsername == "" {
		return c, fmt.Errorf("configure the team and source account before enabling")
	}
	return c, nil
}

func (p *Plugin) OnConfigurationChange() error {
	c, err := p.loadConfiguration()
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.engine != nil && p.config != c {
		return fmt.Errorf("monitor scope is fixed after activation; restore the original settings before enabling")
	}
	p.config = c
	return nil
}

func (p *Plugin) OnActivate() error {
	c, err := p.loadConfiguration()
	if err != nil {
		return err
	}
	e := &engine{api: p.API, config: c}
	e.progress = func(phase string) {
		p.mu.Lock()
		p.status.Phase = phase
		p.mu.Unlock()
	}
	if err := e.initialize(); err != nil {
		return err
	}
	p.mu.Lock()
	p.config = c
	p.engine = e
	p.wake, p.stop, p.done = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	p.status = health{Version: pluginVersion, HistoryCutoff: e.binding.Cutoff}
	p.mu.Unlock()
	go p.run(p.stop, p.done)
	p.signal()
	return nil
}

func (p *Plugin) OnDeactivate() error {
	p.mu.Lock()
	stop, done := p.stop, p.done
	p.stop = nil
	p.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	return nil
}

func (p *Plugin) signal() {
	p.mu.RLock()
	wake := p.wake
	p.mu.RUnlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (p *Plugin) run(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-p.wake:
		case <-ticker.C:
		}
		// Coalesce streaming edits and membership events before querying the server.
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		err := p.engine.reconcile(stop)
		p.mu.Lock()
		if err != nil {
			p.status.Ready = false
			p.status.Error = err.Error()
			p.API.LogError("Monitor reconciliation failed; the next pass will retry", "error", err.Error())
		} else {
			p.status.Ready = true
			p.status.Phase = "Ready"
			p.status.Error = ""
			p.status.LastSuccess = time.Now().UnixMilli()
			p.status.BotCount = p.engine.botCount
			p.status.MemberCount = p.engine.memberCount
			p.status.ChannelIDs = append([]string(nil), p.engine.channelIDs...)
			p.status.Monitors = append([]monitorBinding(nil), p.engine.monitors...)
		}
		p.mu.Unlock()
	}
}

func (p *Plugin) MessageHasBeenPosted(_ *plugin.Context, post *model.Post) {
	p.messageChanged(post, false)
}
func (p *Plugin) MessageHasBeenUpdated(_ *plugin.Context, post, _ *model.Post) {
	p.messageChanged(post, false)
}
func (p *Plugin) MessageHasBeenDeleted(_ *plugin.Context, post *model.Post) {
	p.messageChanged(post, true)
}

func (p *Plugin) messageChanged(post *model.Post, deleted bool) {
	if post != nil && post.GetProp(sourceProp) == nil {
		p.mu.RLock()
		e := p.engine
		p.mu.RUnlock()
		if e != nil {
			if err := e.enqueue(post, deleted); err != nil {
				p.API.LogError("Could not save monitor event; polling will retry the source", "error", err.Error())
			}
		}
		p.signal()
	}
}

func (p *Plugin) UserHasBeenCreated(_ *plugin.Context, _ *model.User)                     { p.signal() }
func (p *Plugin) UserHasLoggedIn(_ *plugin.Context, _ *model.User)                        { p.signal() }
func (p *Plugin) UserHasJoinedTeam(_ *plugin.Context, _ *model.TeamMember, _ *model.User) { p.signal() }

func (p *Plugin) ServeHTTP(_ *plugin.Context, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	userID := r.Header.Get("Mattermost-User-Id")
	if userID == "" || !p.API.HasPermissionTo(userID, model.PermissionManageSystem) {
		http.Error(w, `{"error":"administrator access required"}`, http.StatusForbidden)
		return
	}
	if r.URL.Path != "/status" || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	p.mu.RLock()
	status := p.status
	status.ChannelIDs = append([]string(nil), status.ChannelIDs...)
	p.mu.RUnlock()
	if !status.Ready || time.Since(time.UnixMilli(status.LastSuccess)) > 2*time.Minute {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	if err := json.NewEncoder(w).Encode(status); err != nil {
		p.API.LogWarn("Could not return monitor status", "error", err.Error())
	}
}
