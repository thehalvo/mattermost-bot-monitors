package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

type mirrorRecord struct {
	SourceID      string            `json:"source_id"`
	SourceChannel string            `json:"source_channel"`
	BotID         string            `json:"bot_id"`
	ChannelID     string            `json:"channel_id"`
	MirrorID      string            `json:"mirror_id"`
	StartedAt     int64             `json:"started_at"`
	Files         map[string]string `json:"files"`
	Fingerprint   string            `json:"fingerprint"`
}

type rendered struct {
	Message string         `json:"message"`
	Props   map[string]any `json:"props"`
	FileIDs []string       `json:"file_ids"`
	Deleted bool           `json:"deleted"`
}

func render(post *model.Post) (rendered, error) {
	r := rendered{Message: post.Message, Props: map[string]any{}, FileIDs: post.FileIds, Deleted: post.DeleteAt != 0}
	if r.Deleted {
		r.Message = "This bot message was deleted."
		r.FileIDs = nil
		return r, nil
	}
	// Copy display fields only. Private action contexts must not become shared controls.
	if raw := post.GetProp("attachments"); raw != nil {
		data, err := json.Marshal(raw)
		if err != nil {
			return r, fmt.Errorf("encode message attachments: %w", err)
		}
		var attachments []map[string]any
		if err := json.Unmarshal(data, &attachments); err != nil {
			return r, fmt.Errorf("decode message attachments: %w", err)
		}
		filtered := make([]any, 0, len(attachments))
		for _, attachment := range attachments {
			item := map[string]any{}
			for _, key := range []string{"fallback", "color", "pretext", "text", "author_name", "author_link", "author_icon", "title", "title_link", "image_url", "thumb_url", "footer", "footer_icon", "ts", "fields"} {
				if value, ok := attachment[key]; ok {
					item[key] = value
				}
			}
			filtered = append(filtered, item)
		}
		r.Props["attachments"] = filtered
	}
	if card, ok := post.GetProp("card").(string); ok {
		r.Props["card"] = card
	}
	return r, nil
}

func fingerprint(value rendered) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func (e *engine) mirror(source *model.Post, sourceChannel, botID string, destination *model.Channel) error {
	if source == nil || source.Id == "" || source.UserId != botID || source.ChannelId != sourceChannel || source.GetProp(sourceProp) != nil || source.CreateAt < e.binding.Cutoff {
		return nil
	}
	var record mirrorRecord
	found, err := e.read("post_"+source.Id, &record)
	if err != nil {
		return err
	}
	if !found && source.DeleteAt != 0 {
		return nil
	}
	rendered, err := render(source)
	if err != nil {
		return err
	}
	if rendered.Message == "" && len(rendered.Props) == 0 && len(rendered.FileIDs) == 0 {
		return nil
	}
	hash, err := fingerprint(rendered)
	if err != nil {
		return err
	}
	if !found {
		record = mirrorRecord{SourceID: source.Id, SourceChannel: sourceChannel, BotID: botID, ChannelID: destination.Id, StartedAt: time.Now().UnixMilli(), Files: map[string]string{}}
		if err := e.write("post_"+source.Id, &record); err != nil {
			return err
		}
	}
	if record.SourceChannel != sourceChannel || record.BotID != botID || record.ChannelID != destination.Id {
		return fmt.Errorf("mirror record scope mismatch")
	}
	if record.Fingerprint == hash && record.MirrorID != "" {
		return nil
	}
	if record.Files == nil {
		record.Files = map[string]string{}
	}
	var existing *model.Post
	if record.MirrorID != "" {
		var appErr *model.AppError
		existing, appErr = e.api.GetPost(record.MirrorID)
		if appErr != nil && appErr.StatusCode != http.StatusNotFound {
			return apiError("load mirrored post", appErr)
		}
		if existing == nil || existing.DeleteAt != 0 {
			// An administrator explicitly removed the shared copy. Do not recreate it.
			record.Fingerprint = hash
			return e.write("post_"+source.Id, &record)
		}
	} else if found {
		// Recover a create that succeeded before its durable mapping could be saved.
		existing, err = e.recoverMirror(&record)
		if err != nil {
			return err
		}
		if existing != nil {
			record.MirrorID = existing.Id
		}
	}
	fileIDs := make([]string, 0, len(rendered.FileIDs))
	for _, id := range rendered.FileIDs {
		if record.Files[id] == "" {
			copied, appErr := e.api.CopyFileInfos(botID, []string{id})
			if appErr != nil {
				return apiError("copy shared attachment", appErr)
			}
			if len(copied) != 1 {
				return fmt.Errorf("attachment copy returned an unexpected number of files")
			}
			record.Files[id] = copied[0]
			if err := e.write("post_"+source.Id, &record); err != nil {
				return err
			}
		}
		fileIDs = append(fileIDs, record.Files[id])
	}
	props := rendered.Props
	props[sourceProp] = source.Id
	props["bot_monitor_revision"] = hash
	props["silent_notification"] = true
	var rootID string
	if source.RootId != "" && source.RootId != source.Id && existing == nil {
		var root mirrorRecord
		if _, err := e.read("post_"+source.RootId, &root); err != nil {
			return err
		}
		if root.MirrorID == "" {
			originalRoot, appErr := e.api.GetPost(source.RootId)
			if appErr != nil && appErr.StatusCode != http.StatusNotFound {
				return apiError("read original thread root", appErr)
			}
			if originalRoot != nil && originalRoot.RootId == "" {
				if err := e.mirror(originalRoot, sourceChannel, botID, destination); err != nil {
					return err
				}
				if _, err := e.read("post_"+source.RootId, &root); err != nil {
					return err
				}
			}
		}
		if root.BotID == botID && root.ChannelID == destination.Id && root.MirrorID != "" {
			rootPost, appErr := e.api.GetPost(root.MirrorID)
			if appErr != nil && appErr.StatusCode != http.StatusNotFound {
				return apiError("load shared thread root", appErr)
			}
			if rootPost != nil && rootPost.DeleteAt == 0 {
				rootID = rootPost.Id
			}
		}
	}
	if existing != nil {
		if existing.UserId != botID || existing.ChannelId != destination.Id || existing.GetProp(sourceProp) != source.Id {
			return fmt.Errorf("mirrored post ownership mismatch")
		}
		if existing.Message != rendered.Message || existing.GetProp("bot_monitor_revision") != hash || !slices.Equal(existing.FileIds, fileIDs) {
			existing.Message = rendered.Message
			existing.Type = ""
			existing.FileIds = fileIDs
			existing.SetProps(props)
			updated, appErr := e.api.UpdatePostWithOptions(existing, &model.UpdatePostOptions{FileCreatorID: botID})
			if appErr != nil {
				return apiError("update shared message", appErr)
			}
			if updated == nil || updated.Id == "" {
				return fmt.Errorf("update shared message returned no post; the event remains pending")
			}
			if !slices.Equal(updated.FileIds, fileIDs) {
				return fmt.Errorf("shared message attachments differ after update; the event remains pending")
			}
		}
	} else {
		post := &model.Post{UserId: botID, ChannelId: destination.Id, Message: rendered.Message, FileIds: fileIDs, RootId: rootID}
		post.SetProps(props)
		created, appErr := e.api.CreatePost(post)
		if appErr != nil {
			return apiError("create shared message", appErr)
		}
		if created == nil || created.Id == "" {
			e.api.LogError("CreatePost returned no result; retaining the recovery record", "source_post_id", source.Id)
			return fmt.Errorf("create shared message returned no post; the event remains pending")
		}
		record.MirrorID = created.Id
	}
	record.Fingerprint = hash
	return e.write("post_"+source.Id, &record)
}

func (e *engine) recoverMirror(record *mirrorRecord) (*model.Post, error) {
	before := ""
	for {
		var list *model.PostList
		var appErr *model.AppError
		if before == "" {
			list, appErr = e.api.GetPostsForChannel(record.ChannelID, 0, 200)
		} else {
			list, appErr = e.api.GetPostsBefore(record.ChannelID, before, 0, 200)
		}
		if appErr != nil {
			return nil, apiError("recover shared message", appErr)
		}
		if list == nil {
			return nil, fmt.Errorf("server returned no monitor history")
		}
		for _, post := range list.Posts {
			if post.UserId == record.BotID && post.GetProp(sourceProp) == record.SourceID {
				return post, nil
			}
		}
		if len(list.Order) < 200 {
			return nil, nil
		}
		oldest := list.Posts[list.Order[len(list.Order)-1]]
		if oldest.CreateAt < record.StartedAt-5000 {
			return nil, nil
		}
		if oldest.Id == before {
			return nil, fmt.Errorf("mirror recovery pagination did not advance")
		}
		before = oldest.Id
	}
}
