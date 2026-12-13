package main

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

type memoryAPI struct {
	plugin.API
	kv             map[string][]byte
	team           *model.Team
	target         *model.User
	users          []*model.User
	bots           []*model.Bot
	channels       map[string]*model.Channel
	posts          map[string]*model.Post
	members        map[string]map[string]bool
	creates        int
	updates        int
	fileCopies     int
	failRecord     bool
	failBotRecord  bool
	failCreate     bool
	beforeComplete func()
	admin          bool
}

func missing() *model.AppError {
	return &model.AppError{Id: "missing", StatusCode: http.StatusNotFound}
}
func clonePost(p *model.Post) *model.Post {
	if p == nil {
		return nil
	}
	data, _ := json.Marshal(p)
	var out model.Post
	_ = json.Unmarshal(data, &out)
	return &out
}
func (m *memoryAPI) KVGet(key string) ([]byte, *model.AppError) { return bytes.Clone(m.kv[key]), nil }
func (m *memoryAPI) KVSet(key string, value []byte) *model.AppError {
	if m.failBotRecord && strings.HasPrefix(key, "bot_") {
		m.failBotRecord = false
		return &model.AppError{Id: "injected_channel_record_failure", StatusCode: 500}
	}
	if m.failRecord && strings.HasPrefix(key, "post_") {
		var record mirrorRecord
		_ = json.Unmarshal(value, &record)
		if record.MirrorID != "" {
			m.failRecord = false
			return &model.AppError{Id: "injected_storage_failure", StatusCode: 500}
		}
	}
	m.kv[key] = bytes.Clone(value)
	return nil
}
func (m *memoryAPI) KVList(page, perPage int) ([]string, *model.AppError) {
	keys := make([]string, 0, len(m.kv))
	for key := range m.kv {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	start := min(page*perPage, len(keys))
	end := min(start+perPage, len(keys))
	return keys[start:end], nil
}
func (m *memoryAPI) KVCompareAndDelete(key string, old []byte) (bool, *model.AppError) {
	if m.beforeComplete != nil {
		callback := m.beforeComplete
		m.beforeComplete = nil
		callback()
	}
	if !bytes.Equal(m.kv[key], old) {
		return false, nil
	}
	delete(m.kv, key)
	return true, nil
}
func (m *memoryAPI) GetTeamByName(string) (*model.Team, *model.AppError)     { return m.team, nil }
func (m *memoryAPI) GetUserByUsername(string) (*model.User, *model.AppError) { return m.target, nil }
func (m *memoryAPI) GetUser(id string) (*model.User, *model.AppError) {
	for _, u := range m.users {
		if u.Id == id {
			return u, nil
		}
	}
	for _, b := range m.bots {
		if b.UserId == id {
			return &model.User{Id: id, IsBot: true}, nil
		}
	}
	return nil, missing()
}
func (m *memoryAPI) GetTeamMember(teamID, userID string) (*model.TeamMember, *model.AppError) {
	return &model.TeamMember{TeamId: teamID, UserId: userID}, nil
}
func (m *memoryAPI) GetBots(options *model.BotGetOptions) ([]*model.Bot, *model.AppError) {
	start := min(options.Page*options.PerPage, len(m.bots))
	return m.bots[start:min(start+options.PerPage, len(m.bots))], nil
}
func (m *memoryAPI) GetUsersInTeam(_ string, page, perPage int) ([]*model.User, *model.AppError) {
	start := min(page*perPage, len(m.users))
	return m.users[start:min(start+perPage, len(m.users))], nil
}
func (m *memoryAPI) GetChannel(id string) (*model.Channel, *model.AppError) {
	if c := m.channels[id]; c != nil {
		return c, nil
	}
	return nil, missing()
}
func (m *memoryAPI) GetChannelByName(team, name string, _ bool) (*model.Channel, *model.AppError) {
	for _, c := range m.channels {
		if c.TeamId == team && c.Name == name {
			return c, nil
		}
	}
	return nil, missing()
}
func (m *memoryAPI) CreateChannel(c *model.Channel) (*model.Channel, *model.AppError) {
	c.Id = model.NewId()
	c.CreateAt = time.Now().UnixMilli()
	c.Props = nil
	m.channels[c.Id] = c
	m.members[c.Id] = map[string]bool{}
	return c, nil
}
func (m *memoryAPI) GetChannelMembers(id string, page, perPage int) (model.ChannelMembers, *model.AppError) {
	var members model.ChannelMembers
	for user := range m.members[id] {
		members = append(members, model.ChannelMember{ChannelId: id, UserId: user})
	}
	sort.Slice(members, func(i, j int) bool { return members[i].UserId < members[j].UserId })
	start := min(page*perPage, len(members))
	return members[start:min(start+perPage, len(members))], nil
}
func (m *memoryAPI) AddChannelMember(id, user string) (*model.ChannelMember, *model.AppError) {
	if m.members[id] == nil {
		m.members[id] = map[string]bool{}
	}
	m.members[id][user] = true
	return &model.ChannelMember{ChannelId: id, UserId: user}, nil
}
func (m *memoryAPI) GetChannelsForTeamForUser(_, _ string, _ bool) ([]*model.Channel, *model.AppError) {
	channels := []*model.Channel{}
	for _, c := range m.channels {
		channels = append(channels, c)
	}
	return channels, nil
}
func (m *memoryAPI) postList(channel string, predicate func(*model.Post) bool, limit int) *model.PostList {
	posts := []*model.Post{}
	for _, post := range m.posts {
		if post.ChannelId == channel && predicate(post) {
			posts = append(posts, post)
		}
	}
	sort.Slice(posts, func(i, j int) bool {
		if posts[i].CreateAt == posts[j].CreateAt {
			return posts[i].Id > posts[j].Id
		}
		return posts[i].CreateAt > posts[j].CreateAt
	})
	list := model.NewPostList()
	for _, p := range posts[:min(len(posts), limit)] {
		list.AddPost(clonePost(p))
		list.AddOrder(p.Id)
	}
	return list
}
func (m *memoryAPI) GetPostsSince(channel string, since int64) (*model.PostList, *model.AppError) {
	return m.postList(channel, func(p *model.Post) bool { return p.UpdateAt > since }, 1000), nil
}
func (m *memoryAPI) GetPostsForChannel(channel string, page, perPage int) (*model.PostList, *model.AppError) {
	if page != 0 {
		panic("unexpected page")
	}
	return m.postList(channel, func(p *model.Post) bool { return p.DeleteAt == 0 }, perPage), nil
}
func (m *memoryAPI) GetPostsBefore(channel, before string, page, perPage int) (*model.PostList, *model.AppError) {
	old := m.posts[before]
	return m.postList(channel, func(p *model.Post) bool {
		return p.DeleteAt == 0 && (p.CreateAt < old.CreateAt || p.CreateAt == old.CreateAt && p.Id < old.Id)
	}, perPage), nil
}
func (m *memoryAPI) GetPost(id string) (*model.Post, *model.AppError) {
	if p := m.posts[id]; p != nil && p.DeleteAt == 0 {
		return clonePost(p), nil
	}
	return nil, missing()
}
func (m *memoryAPI) CreatePost(p *model.Post) (*model.Post, *model.AppError) {
	if m.failCreate {
		return nil, &model.AppError{Id: "injected_post_failure", StatusCode: 500}
	}
	p = clonePost(p)
	p.Id = model.NewId()
	p.CreateAt = time.Now().UnixMilli()
	p.UpdateAt = p.CreateAt
	m.posts[p.Id] = p
	m.creates++
	return clonePost(p), nil
}
func (m *memoryAPI) UpdatePostWithOptions(p *model.Post, options *model.UpdatePostOptions) (*model.Post, *model.AppError) {
	if options == nil || options.FileCreatorID != p.UserId {
		return nil, &model.AppError{Id: "attachment_creator_required", StatusCode: 400}
	}
	m.posts[p.Id] = clonePost(p)
	m.updates++
	return clonePost(p), nil
}
func (m *memoryAPI) CopyFileInfos(_ string, ids []string) ([]string, *model.AppError) {
	m.fileCopies += len(ids)
	var out []string
	for range ids {
		out = append(out, model.NewId())
	}
	return out, nil
}
func (m *memoryAPI) HasPermissionTo(_ string, _ *model.Permission) bool { return m.admin }

func fixture(t *testing.T) (*engine, *memoryAPI, *model.Bot, *model.Channel) {
	t.Helper()
	target := &model.User{Id: model.NewId(), Username: "recipient"}
	team := &model.Team{Id: model.NewId(), Name: "workspace"}
	bot := &model.Bot{UserId: model.NewId(), Username: "assistantbot", DisplayName: "Assistant Bot"}
	dm := &model.Channel{Id: model.NewId(), Type: model.ChannelTypeDirect, Name: target.Id + "__" + bot.UserId}
	m := &memoryAPI{kv: map[string][]byte{}, team: team, target: target, users: []*model.User{target, {Id: model.NewId(), Username: "member"}}, bots: []*model.Bot{bot}, channels: map[string]*model.Channel{dm.Id: dm}, posts: map[string]*model.Post{}, members: map[string]map[string]bool{}}
	e := &engine{api: m, config: configuration{TeamName: "workspace", TargetUsername: "recipient", GitHubChannel: "github-monitor", IncludeHistory: true}}
	if err := e.initialize(); err != nil {
		t.Fatal(err)
	}
	return e, m, bot, dm
}
func addSource(m *memoryAPI, b *model.Bot, dm *model.Channel, message string, at int64) *model.Post {
	p := &model.Post{Id: model.NewId(), ChannelId: dm.Id, UserId: b.UserId, Message: message, CreateAt: at, UpdateAt: at}
	m.posts[p.Id] = p
	return p
}
func copyFor(t *testing.T, m *memoryAPI, id string) *model.Post {
	t.Helper()
	var found *model.Post
	for _, p := range m.posts {
		if p.GetProp(sourceProp) == id {
			if found != nil {
				t.Fatal("duplicate shared message")
			}
			found = p
		}
	}
	if found == nil {
		t.Fatal("missing shared message")
	}
	return found
}

func TestReconcileMembershipDiscoveryAndPrivacy(t *testing.T) {
	e, m, bot, dm := fixture(t)
	source := addSource(m, bot, dm, "past bot message", 100)
	private := addSource(m, bot, dm, "human reply", 101)
	private.UserId = m.target.Id
	other := &model.Channel{Id: model.NewId(), Type: model.ChannelTypeDirect, Name: model.NewId() + "__" + bot.UserId}
	m.channels[other.Id] = other
	addSource(m, bot, other, "another person's message", 102)
	group := &model.Channel{Id: model.NewId(), Type: model.ChannelTypeGroup, Name: dm.Name}
	m.channels[group.Id] = group
	addSource(m, bot, group, "group message", 103)
	m.users = append(m.users, &model.User{Id: model.NewId(), IsBot: true}, &model.User{Id: model.NewId(), DeleteAt: 1})
	if err := e.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	shared := copyFor(t, m, source.Id)
	if m.creates != 1 || len(m.members[shared.ChannelId]) != 2 {
		t.Fatal("unexpected sharing scope or membership")
	}
	newUser := &model.User{Id: model.NewId(), Username: "newmember"}
	m.users = append(m.users, newUser)
	newBot := &model.Bot{UserId: model.NewId(), Username: "newbot"}
	m.bots = append(m.bots, newBot)
	if err := e.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	if e.botCount != 2 || e.memberCount != 3 || m.creates != 1 {
		t.Fatal("reconciliation was not idempotent")
	}
	for _, id := range e.channelIDs {
		if !m.members[id][newUser.Id] {
			t.Fatal("new user was not enrolled")
		}
	}
}

func TestGitHubReusesExistingChannelAndCollisionsStayIsolated(t *testing.T) {
	e, m, bot, _ := fixture(t)
	bot.Username = "github"
	existing := &model.Channel{Id: model.NewId(), TeamId: m.team.Id, Type: model.ChannelTypeOpen, Name: "github-monitor"}
	m.channels[existing.Id] = existing
	got, err := e.ensureMonitor(bot)
	if err != nil || got.Id != existing.Id {
		t.Fatalf("existing channel not reused: %v", err)
	}
	other := &model.Bot{UserId: model.NewId(), Username: "assistantbot"}
	collision := &model.Channel{Id: model.NewId(), TeamId: m.team.Id, Type: model.ChannelTypeOpen, Name: monitorName(other.Username, other.UserId)}
	m.channels[collision.Id] = collision
	got, err = e.ensureMonitor(other)
	if err != nil {
		t.Fatal(err)
	}
	if got.Id == collision.Id || got.Header == "" {
		t.Fatal("claimed an unrelated channel")
	}
}

func TestChannelCreationRecoversAfterMappingWriteFailure(t *testing.T) {
	e, m, bot, _ := fixture(t)
	m.failBotRecord = true
	if _, err := e.ensureMonitor(bot); err == nil {
		t.Fatal("expected injected failure")
	}
	count := len(m.channels)
	restarted := &engine{api: m, config: e.config, binding: e.binding}
	channel, err := restarted.ensureMonitor(bot)
	if err != nil {
		t.Fatal(err)
	}
	if channel == nil || len(m.channels) != count {
		t.Fatal("channel creation was repeated")
	}
}

func TestMessagesOnlyAfterCutoffAndScopeBinding(t *testing.T) {
	e, m, bot, dm := fixture(t)
	e.binding.Cutoff = 1000
	addSource(m, bot, dm, "old", 999)
	fresh := addSource(m, bot, dm, "new", 1001)
	if err := e.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	copyFor(t, m, fresh.Id)
	if m.creates != 1 {
		t.Fatal("history crossed cutoff")
	}
	restarted := &engine{api: m, config: e.config}
	if err := restarted.initialize(); err != nil {
		t.Fatal(err)
	}
	restarted.config.TargetUsername = "different"
	if err := restarted.initialize(); err == nil {
		t.Fatal("changed scope accepted")
	}
}

func TestMirrorFilesEditsDeletionAndThread(t *testing.T) {
	e, m, bot, dm := fixture(t)
	destination, err := e.ensureMonitor(bot)
	if err != nil {
		t.Fatal(err)
	}
	root := addSource(m, bot, dm, "original", 100)
	root.FileIds = []string{model.NewId()}
	root.AddProp("attachments", []map[string]any{{"text": "visible", "actions": []any{map[string]any{"integration": map[string]any{"context": "private"}}}}})
	root.AddProp("private_session", "secret")
	if err := e.mirror(root, dm.Id, bot.UserId, destination); err != nil {
		t.Fatal(err)
	}
	shared := copyFor(t, m, root.Id)
	if reflect.DeepEqual(shared.FileIds, root.FileIds) || m.fileCopies != 1 {
		t.Fatal("attachments were not copied")
	}
	data, _ := json.Marshal(shared.GetProps())
	if strings.Contains(string(data), "private") || strings.Contains(string(data), "actions") {
		t.Fatal("private action data was shared")
	}
	reply := addSource(m, bot, dm, "reply", 101)
	reply.RootId = root.Id
	if err := e.mirror(reply, dm.Id, bot.UserId, destination); err != nil {
		t.Fatal(err)
	}
	if copyFor(t, m, reply.Id).RootId != shared.Id {
		t.Fatal("thread was not mapped")
	}
	root.Message = "edited"
	root.FileIds = append(root.FileIds, model.NewId())
	if err := e.mirror(root, dm.Id, bot.UserId, destination); err != nil {
		t.Fatal(err)
	}
	if m.fileCopies != 2 || copyFor(t, m, root.Id).Message != "edited" {
		t.Fatal("edit did not propagate")
	}
	root.DeleteAt = 200
	if err := e.mirror(root, dm.Id, bot.UserId, destination); err != nil {
		t.Fatal(err)
	}
	shared = copyFor(t, m, root.Id)
	if shared.Message != "This bot message was deleted." || len(shared.FileIds) != 0 || shared.GetProp("attachments") != nil {
		t.Fatal("deleted content remains visible")
	}
	if copyFor(t, m, reply.Id).DeleteAt != 0 {
		t.Fatal("deleted unrelated thread replies")
	}
}

func TestCrashAfterCreateRecoversWithoutDuplicate(t *testing.T) {
	e, m, bot, dm := fixture(t)
	destination, err := e.ensureMonitor(bot)
	if err != nil {
		t.Fatal(err)
	}
	source := addSource(m, bot, dm, "one copy", 100)
	m.failRecord = true
	if err := e.mirror(source, dm.Id, bot.UserId, destination); err == nil {
		t.Fatal("expected injected failure")
	}
	restarted := &engine{api: m, config: e.config, binding: e.binding}
	if err := restarted.mirror(source, dm.Id, bot.UserId, destination); err != nil {
		t.Fatal(err)
	}
	copyFor(t, m, source.Id)
	if m.creates != 1 {
		t.Fatal("duplicated a committed message")
	}
}

func TestDurableQueueRetainsConcurrentEvent(t *testing.T) {
	e, m, bot, dm := fixture(t)
	destination, err := e.ensureMonitor(bot)
	if err != nil {
		t.Fatal(err)
	}
	source := addSource(m, bot, dm, "initial", 100)
	if err := e.enqueue(source, false); err != nil {
		t.Fatal(err)
	}
	m.beforeComplete = func() {
		source.Message = "newer edit"
		if err := e.enqueue(source, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.processPending(map[string]*model.Channel{bot.UserId: destination}, nil); err != nil {
		t.Fatal(err)
	}
	if len(m.kv["pending_"+source.Id]) == 0 {
		t.Fatal("lost concurrent update")
	}
	if err := e.processPending(map[string]*model.Channel{bot.UserId: destination}, nil); err != nil {
		t.Fatal(err)
	}
	if copyFor(t, m, source.Id).Message != "newer edit" || len(m.kv["pending_"+source.Id]) != 0 {
		t.Fatal("newer event not completed")
	}
}

func TestOverflowBackfillAndMissingDeletedSource(t *testing.T) {
	e, m, bot, dm := fixture(t)
	var first *model.Post
	for i := 0; i < 1005; i++ {
		p := addSource(m, bot, dm, fmt.Sprintf("message %d", i), int64(i+1))
		if first == nil {
			first = p
		}
	}
	if err := e.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	if m.creates != 1005 {
		t.Fatalf("incomplete backfill: %d", m.creates)
	}
	delete(m.posts, first.Id)
	var channelID string
	if _, err := e.read("bot_"+bot.UserId, &channelID); err != nil {
		t.Fatal(err)
	}
	if err := e.fullAudit(dm.Id, bot.UserId, m.channels[channelID], nil); err != nil {
		t.Fatal(err)
	}
	if copyFor(t, m, first.Id).Message != "This bot message was deleted." {
		t.Fatal("missing source not removed from mirror")
	}
}

func TestFailureDoesNotAdvanceCursor(t *testing.T) {
	e, m, bot, dm := fixture(t)
	addSource(m, bot, dm, "retry me", 100)
	m.failCreate = true
	if err := e.reconcile(nil); err == nil {
		t.Fatal("expected failure")
	}
	if len(m.kv["cursor_"+dm.Id]) != 0 {
		t.Fatal("cursor advanced after failure")
	}
	m.failCreate = false
	if err := e.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	if m.creates != 1 {
		t.Fatal("message not retried")
	}
}

func TestStatusRequiresAdministrator(t *testing.T) {
	m := &memoryAPI{}
	p := &Plugin{status: health{Ready: true, LastSuccess: time.Now().UnixMilli()}}
	p.SetAPI(m)
	request := httptest.NewRequest(http.MethodGet, "/status", nil)
	request.Header.Set("Mattermost-User-Id", model.NewId())
	response := httptest.NewRecorder()
	p.ServeHTTP(nil, response, request)
	if response.Code != http.StatusForbidden {
		t.Fatal("status leaked to ordinary user")
	}
	m.admin = true
	response = httptest.NewRecorder()
	p.ServeHTTP(nil, response, request)
	if response.Code != http.StatusOK {
		t.Fatal("admin cannot read status")
	}
}

func TestRenderedAttachmentsUseRPCSupportedTypes(t *testing.T) {
	source := &model.Post{Message: "notification"}
	source.AddProp("attachments", []any{map[string]any{"text": "notification body", "fields": []any{map[string]any{"title": "status", "value": "ready"}}}})
	value, err := render(source)
	if err != nil {
		t.Fatal(err)
	}
	post := &model.Post{Message: value.Message}
	post.SetProps(value.Props)
	var wire bytes.Buffer
	if err := gob.NewEncoder(&wire).Encode(post); err != nil {
		t.Fatalf("plugin RPC cannot encode the shared post: %v", err)
	}
}
