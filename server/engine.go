package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

type engine struct {
	progress    func(string)
	api         plugin.API
	config      configuration
	binding     binding
	botCount    int
	memberCount int
	channelIDs  []string
	monitors    []monitorBinding
}

type monitorBinding struct {
	BotID     string `json:"bot_id"`
	Username  string `json:"username"`
	ChannelID string `json:"channel_id"`
}

type channelIntent struct {
	Name      string `json:"name"`
	StartedAt int64  `json:"started_at"`
	Header    string `json:"header"`
	Purpose   string `json:"purpose"`
}

func apiError(operation string, err *model.AppError) error {
	// Server details can contain message text or credentials. Keep diagnostics to identifiers.
	return fmt.Errorf("%s: %s (HTTP %d)", operation, err.Id, err.StatusCode)
}

func (e *engine) read(key string, target any) (bool, error) {
	data, err := e.api.KVGet(key)
	if err != nil {
		return false, apiError("read monitor state", err)
	}
	if len(data) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(data, target); err != nil {
		return false, fmt.Errorf("decode monitor state %s: %w", key, err)
	}
	return true, nil
}

func (e *engine) write(key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := e.api.KVSet(key, data); err != nil {
		return apiError("save monitor state", err)
	}
	return nil
}

func (e *engine) initialize() error {
	team, appErr := e.api.GetTeamByName(e.config.TeamName)
	if appErr != nil {
		return apiError("resolve monitor team", appErr)
	}
	if team == nil {
		return fmt.Errorf("server returned no monitor team")
	}
	user, appErr := e.api.GetUserByUsername(e.config.TargetUsername)
	if appErr != nil {
		return apiError("resolve source account", appErr)
	}
	if user == nil {
		return fmt.Errorf("server returned no source account")
	}
	if team.DeleteAt != 0 || user.DeleteAt != 0 || user.IsBot {
		return fmt.Errorf("monitor team and source account must be active")
	}
	if _, appErr = e.api.GetTeamMember(team.Id, user.Id); appErr != nil {
		return apiError("verify source team membership", appErr)
	}
	found, err := e.read("binding", &e.binding)
	if err != nil {
		return err
	}
	if found {
		if e.binding.TeamID != team.Id || e.binding.TargetID != user.Id || e.binding.Config != e.config {
			return fmt.Errorf("settings differ from the established monitor scope")
		}
		return nil
	}
	cutoff := time.Now().UnixMilli()
	if e.config.IncludeHistory {
		cutoff = 0
	}
	e.binding = binding{TeamID: team.Id, TargetID: user.Id, Cutoff: cutoff, Config: e.config}
	return e.write("binding", &e.binding)
}

func stopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func (e *engine) reconcile(stop <-chan struct{}) error {
	if e.progress != nil {
		e.progress("Checking bot channels and team membership")
	}
	bots := make(map[string]*model.Bot)
	for page := 0; ; page++ {
		batch, err := e.api.GetBots(&model.BotGetOptions{Page: page, PerPage: 100, IncludeDeleted: true})
		if err != nil {
			return apiError("list bots", err)
		}
		for _, bot := range batch {
			bots[bot.UserId] = bot
		}
		if len(batch) < 100 {
			break
		}
	}
	users := []*model.User{}
	for page := 0; ; page++ {
		batch, err := e.api.GetUsersInTeam(e.binding.TeamID, page, 100)
		if err != nil {
			return apiError("list team members", err)
		}
		for _, user := range batch {
			if !user.IsBot && user.DeleteAt == 0 {
				users = append(users, user)
			}
		}
		if len(batch) < 100 {
			break
		}
	}
	destinations := make(map[string]*model.Channel)
	ids := make([]string, 0, len(bots))
	for id := range bots {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var failures []error
	for _, id := range ids {
		if stopped(stop) {
			return nil
		}
		bot := bots[id]
		channel, err := e.ensureMonitor(bot)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if channel == nil {
			continue
		}
		destinations[id] = channel
		if err := e.ensureMembers(channel, users); err != nil {
			failures = append(failures, err)
		}
	}
	channels, appErr := e.api.GetChannelsForTeamForUser(e.binding.TeamID, e.binding.TargetID, true)
	if appErr != nil {
		return apiError("list source channels", appErr)
	}
	if err := e.processPending(destinations, stop); err != nil {
		failures = append(failures, err)
	}
	for _, channel := range channels {
		if stopped(stop) {
			return nil
		}
		botID := sourceBot(channel, e.binding.TargetID)
		if destinations[botID] == nil {
			continue
		}
		if e.progress != nil {
			e.progress("Synchronizing messages from @" + bots[botID].Username)
		}
		if err := e.syncChannel(channel, botID, destinations[botID], stop); err != nil {
			failures = append(failures, fmt.Errorf("bot %s: %w", bots[botID].Username, err))
		}
	}
	e.botCount, e.memberCount = len(destinations), len(users)
	e.channelIDs = nil
	e.monitors = nil
	for id, channel := range destinations {
		e.channelIDs = append(e.channelIDs, channel.Id)
		e.monitors = append(e.monitors, monitorBinding{BotID: id, Username: bots[id].Username, ChannelID: channel.Id})
	}
	sort.Strings(e.channelIDs)
	sort.Slice(e.monitors, func(i, j int) bool { return e.monitors[i].Username < e.monitors[j].Username })
	return errors.Join(failures...)
}

func sourceBot(channel *model.Channel, targetID string) string {
	if channel.Type != model.ChannelTypeDirect {
		return ""
	}
	parts := strings.Split(channel.Name, "__")
	if len(parts) != 2 {
		return ""
	}
	if parts[0] == targetID && parts[1] != targetID {
		return parts[1]
	}
	if parts[1] == targetID && parts[0] != targetID {
		return parts[0]
	}
	return ""
}

var invalidSlug = regexp.MustCompile(`[^a-z0-9]+`)

func monitorName(username, id string) string {
	slug := strings.Trim(invalidSlug.ReplaceAllString(strings.ToLower(username), "-"), "-")
	if slug == "" {
		slug = id
	}
	if len(slug) > 43 {
		slug = slug[:43]
	}
	return "bot-" + slug + "-monitor"
}

func (e *engine) ensureMonitor(bot *model.Bot) (*model.Channel, error) {
	var channelID string
	found, err := e.read("bot_"+bot.UserId, &channelID)
	if err != nil {
		return nil, err
	}
	var channel *model.Channel
	var appErr *model.AppError
	if found {
		channel, appErr = e.api.GetChannel(channelID)
		if appErr != nil {
			return nil, apiError("load monitor channel", appErr)
		}
		if channel == nil {
			return nil, fmt.Errorf("server returned no monitor channel")
		}
	} else {
		if bot.DeleteAt != 0 {
			return nil, nil
		}
		name := monitorName(bot.Username, bot.UserId)
		reuseGitHub := bot.Username == "github" && e.config.GitHubChannel != ""
		if reuseGitHub {
			name = e.config.GitHubChannel
		}
		var intent channelIntent
		hasIntent, err := e.read("createbot_"+bot.UserId, &intent)
		if err != nil {
			return nil, err
		}
		if hasIntent {
			name = intent.Name
		}
		channel, appErr = e.api.GetChannelByName(e.binding.TeamID, name, true)
		if appErr != nil && appErr.StatusCode != http.StatusNotFound {
			return nil, apiError("find monitor channel", appErr)
		}
		owned := func(channel *model.Channel) bool {
			return hasIntent && channel.Name == intent.Name && channel.CreatorId == e.binding.TargetID && channel.Header == intent.Header && channel.Purpose == intent.Purpose && channel.CreateAt >= intent.StartedAt-5000
		}
		if channel != nil && !reuseGitHub && !owned(channel) {
			if hasIntent {
				return nil, fmt.Errorf("monitor creation intent does not match the existing channel")
			}
			name = strings.TrimSuffix(name, "-monitor") + "-" + bot.UserId[:8] + "-monitor"
			channel, appErr = e.api.GetChannelByName(e.binding.TeamID, name, true)
			if appErr != nil && appErr.StatusCode != http.StatusNotFound {
				return nil, apiError("find alternate monitor", appErr)
			}
			if channel != nil {
				return nil, fmt.Errorf("monitor channel name is already in use")
			}
		}
		if channel == nil {
			if !hasIntent {
				intent = channelIntent{Name: name, StartedAt: time.Now().UnixMilli(), Header: "Messages sent by @" + bot.Username + " to @" + e.config.TargetUsername + " are shared here with this team.", Purpose: "Shared bot messages. Membership is maintained automatically by Bot Monitors."}
				if err := e.write("createbot_"+bot.UserId, &intent); err != nil {
					return nil, err
				}
			}
			display := bot.DisplayName
			if display == "" {
				display = bot.Username
			}
			runes := []rune(display)
			if len(runes) > 56 {
				display = string(runes[:56])
			}
			channel, appErr = e.api.CreateChannel(&model.Channel{
				TeamId: e.binding.TeamID, Type: model.ChannelTypeOpen, Name: name, DisplayName: display + " Monitor",
				Header: intent.Header, Purpose: intent.Purpose,
				CreatorId: e.binding.TargetID,
			})
			if appErr != nil {
				return nil, apiError("create monitor channel", appErr)
			}
			if channel == nil {
				return nil, fmt.Errorf("server did not confirm monitor creation")
			}
		}
		if channel.TeamId != e.binding.TeamID || channel.Type != model.ChannelTypeOpen {
			return nil, fmt.Errorf("monitor destination must be public in the configured team")
		}
		if err := e.write("bot_"+bot.UserId, channel.Id); err != nil {
			return nil, err
		}
	}
	if channel.TeamId != e.binding.TeamID || channel.Type != model.ChannelTypeOpen {
		return nil, fmt.Errorf("monitor destination changed scope or privacy")
	}
	if channel.DeleteAt != 0 {
		return nil, fmt.Errorf("monitor channel %s is archived", channel.Name)
	}
	return channel, nil
}

func (e *engine) ensureMembers(channel *model.Channel, users []*model.User) error {
	members := make(map[string]bool)
	for page := 0; ; page++ {
		batch, err := e.api.GetChannelMembers(channel.Id, page, 200)
		if err != nil {
			return apiError("list monitor members", err)
		}
		for _, member := range batch {
			members[member.UserId] = true
		}
		if len(batch) < 200 {
			break
		}
	}
	for _, user := range users {
		if members[user.Id] {
			continue
		}
		if _, err := e.api.AddChannelMember(channel.Id, user.Id); err != nil {
			return apiError("add monitor member", err)
		}
	}
	return nil
}

func (e *engine) syncChannel(source *model.Channel, botID string, destination *model.Channel, stop <-chan struct{}) error {
	var cursor int64
	found, err := e.read("cursor_"+source.Id, &cursor)
	if err != nil {
		return err
	}
	if !found {
		cursor = e.binding.Cutoff
	}
	started := time.Now().UnixMilli()
	list, appErr := e.api.GetPostsSince(source.Id, max(0, cursor-1000))
	if appErr != nil {
		return apiError("read source changes", appErr)
	}
	if list == nil {
		return fmt.Errorf("server returned no source changes")
	}
	if len(list.Order) >= 1000 {
		// The API limits change queries to 1000 rows. A full audit avoids advancing past omitted rows.
		if err := e.fullAudit(source.Id, botID, destination, stop); err != nil {
			return err
		}
	} else {
		posts := make([]*model.Post, 0, len(list.Posts))
		for _, post := range list.Posts {
			posts = append(posts, post)
		}
		sort.Slice(posts, func(i, j int) bool {
			if posts[i].CreateAt == posts[j].CreateAt {
				return posts[i].Id < posts[j].Id
			}
			return posts[i].CreateAt < posts[j].CreateAt
		})
		for _, post := range posts {
			if stopped(stop) {
				return nil
			}
			if err := e.mirror(post, source.Id, botID, destination); err != nil {
				return err
			}
		}
	}
	if stopped(stop) {
		return nil
	}
	return e.write("cursor_"+source.Id, started)
}

func (e *engine) fullAudit(sourceID, botID string, destination *model.Channel, stop <-chan struct{}) error {
	posts := []*model.Post{}
	before := ""
	for {
		if stopped(stop) {
			return nil
		}
		var list *model.PostList
		var appErr *model.AppError
		if before == "" {
			list, appErr = e.api.GetPostsForChannel(sourceID, 0, 200)
		} else {
			list, appErr = e.api.GetPostsBefore(sourceID, before, 0, 200)
		}
		if appErr != nil {
			return apiError("audit source channel", appErr)
		}
		if list == nil {
			return fmt.Errorf("server returned no source history")
		}
		if len(list.Order) == 0 {
			break
		}
		oldest := list.Posts[list.Order[len(list.Order)-1]]
		for _, id := range list.Order {
			if list.Posts[id].CreateAt >= e.binding.Cutoff {
				posts = append(posts, list.Posts[id])
			}
		}
		if len(list.Order) < 200 || oldest.CreateAt < e.binding.Cutoff {
			break
		}
		if before == oldest.Id {
			return fmt.Errorf("source pagination did not advance")
		}
		before = oldest.Id
	}
	sort.Slice(posts, func(i, j int) bool { return posts[i].CreateAt < posts[j].CreateAt })
	for _, post := range posts {
		if stopped(stop) {
			return nil
		}
		if err := e.mirror(post, sourceID, botID, destination); err != nil {
			return err
		}
	}
	// Deleted posts are absent from channel history. Audit durable records as well.
	for page := 0; ; page++ {
		keys, appErr := e.api.KVList(page, 200)
		if appErr != nil {
			return apiError("list mirror records", appErr)
		}
		for _, key := range keys {
			if stopped(stop) {
				return nil
			}
			if !strings.HasPrefix(key, "post_") {
				continue
			}
			var record mirrorRecord
			if _, err := e.read(key, &record); err != nil {
				return err
			}
			if record.SourceChannel != sourceID {
				continue
			}
			post, appErr := e.api.GetPost(record.SourceID)
			if appErr != nil {
				if appErr.StatusCode != http.StatusNotFound {
					return apiError("audit source post", appErr)
				}
				post = &model.Post{Id: record.SourceID, ChannelId: sourceID, UserId: botID, CreateAt: e.binding.Cutoff, DeleteAt: time.Now().UnixMilli()}
			}
			if err := e.mirror(post, sourceID, botID, destination); err != nil {
				return err
			}
		}
		if len(keys) < 200 {
			break
		}
	}
	return nil
}
