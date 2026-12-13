package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

type pendingEvent struct {
	SourceID  string `json:"source_id"`
	ChannelID string `json:"channel_id"`
	BotID     string `json:"bot_id"`
	CreateAt  int64  `json:"create_at"`
	Deleted   bool   `json:"deleted"`
	Nonce     string `json:"nonce"`
}

func (e *engine) enqueue(post *model.Post, deleted bool) error {
	if post.CreateAt < e.binding.Cutoff {
		return nil
	}
	channel, appErr := e.api.GetChannel(post.ChannelId)
	if appErr != nil {
		return apiError("inspect message channel", appErr)
	}
	if channel == nil {
		return fmt.Errorf("server returned no message channel")
	}
	if sourceBot(channel, e.binding.TargetID) != post.UserId {
		return nil
	}
	user, appErr := e.api.GetUser(post.UserId)
	if appErr != nil {
		return apiError("inspect message author", appErr)
	}
	if user == nil {
		return fmt.Errorf("server returned no message author")
	}
	if !user.IsBot {
		return nil
	}
	return e.write("pending_"+post.Id, pendingEvent{SourceID: post.Id, ChannelID: post.ChannelId, BotID: post.UserId, CreateAt: post.CreateAt, Deleted: deleted, Nonce: model.NewId()})
}

func (e *engine) processPending(destinations map[string]*model.Channel, stop <-chan struct{}) error {
	var pending []string
	for page := 0; ; page++ {
		keys, appErr := e.api.KVList(page, 200)
		if appErr != nil {
			return apiError("list pending monitor events", appErr)
		}
		for _, key := range keys {
			if strings.HasPrefix(key, "pending_") {
				pending = append(pending, key)
			}
		}
		if len(keys) < 200 {
			break
		}
	}
	var failures []error
	for _, key := range pending {
		if stopped(stop) {
			break
		}
		if err := e.processEvent(key, destinations); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (e *engine) processEvent(key string, destinations map[string]*model.Channel) error {
	data, appErr := e.api.KVGet(key)
	if appErr != nil {
		return apiError("read pending monitor event", appErr)
	}
	if len(data) == 0 {
		return nil
	}
	var event pendingEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return fmt.Errorf("decode pending monitor event: %w", err)
	}
	destination := destinations[event.BotID]
	if destination == nil {
		return fmt.Errorf("pending bot monitor is not available")
	}
	post, appErr := e.api.GetPost(event.SourceID)
	if appErr != nil && appErr.StatusCode != http.StatusNotFound {
		return apiError("read pending source post", appErr)
	}
	if post == nil || event.Deleted {
		post = &model.Post{Id: event.SourceID, ChannelId: event.ChannelID, UserId: event.BotID, CreateAt: event.CreateAt, DeleteAt: time.Now().UnixMilli()}
	}
	if err := e.mirror(post, event.ChannelID, event.BotID, destination); err != nil {
		return err
	}
	// A newer hook may have replaced this event while the mirror was being written.
	if _, appErr := e.api.KVCompareAndDelete(key, data); appErr != nil {
		return apiError("complete monitor event", appErr)
	}
	return nil
}
