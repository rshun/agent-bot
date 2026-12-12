package telegram

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/rshun/agent-bot/internal/platform"
)

const (
	// fileLimit is the largest file a bot can upload.
	fileLimit = 50 << 20
	// photoLimit is the largest picture sendPhoto takes; bigger ones go as documents.
	photoLimit = 10 << 20
)

// FileLimit is the largest file in bytes Telegram accepts from a bot.
func (b *Bot) FileLimit() int64 { return fileLimit }

// SendFile uploads one file. Pictures go as photos and everything else as documents; a photo
// Telegram refuses is sent again as a document, which accepts any bytes.
func (b *Bot) SendFile(ctx context.Context, chatID, replyTo string, f platform.OutFile) error {
	return b.sendFileInThread(ctx, chatID, "", replyTo, f)
}

func (b *Bot) sendFileInThread(ctx context.Context, chatID, threadID, replyTo string, f platform.OutFile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	baseChatID, scopedThread := platform.SplitScopedChatID(chatID)
	if strings.TrimSpace(threadID) == "" {
		threadID = scopedThread
	}
	id, err := strconv.ParseInt(baseChatID, 10, 64)
	if err != nil {
		return fmt.Errorf("chat id: %w", err)
	}
	var tid int
	if strings.TrimSpace(threadID) != "" {
		if parsedTID, tErr := strconv.Atoi(strings.TrimSpace(threadID)); tErr == nil && parsedTID > 0 {
			tid = parsedTID
		}
	}
	var reply int
	if replyTo != "" {
		if reply, err = strconv.Atoi(replyTo); err != nil {
			return fmt.Errorf("reply id: %w", err)
		}
	}
	body, size, err := f.Open()
	if err != nil {
		return err
	}
	if isPhoto(f.Name) && size <= photoLimit {
		err := b.uploadMedia("sendPhoto", "photo", id, tid, reply, f.Caption, "", f.Name, body)
		body.Close()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The error is not logged here: it can embed the request URL, which holds the bot token.
		slog.Warn("sendPhoto failed, sending as document", "chat", baseChatID)
		// The upload consumed the first reader, so open the file again.
		if body, _, err = f.Open(); err != nil {
			return err
		}
	} else if isAudio(f.Name) {
		title := strings.TrimSuffix(f.Name, filepath.Ext(f.Name))
		err := b.uploadMedia("sendAudio", "audio", id, tid, reply, f.Caption, title, f.Name, body)
		body.Close()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("sendAudio failed, sending as document", "chat", baseChatID)
		if body, _, err = f.Open(); err != nil {
			return err
		}
	}
	defer body.Close()
	return b.uploadMedia("sendDocument", "document", id, tid, reply, f.Caption, "", f.Name, body)
}

func (b *Bot) uploadMedia(endpoint, field string, chatID int64, threadID, reply int, caption, title, fileName string, body io.Reader) error {
	if threadID <= 0 {
		switch endpoint {
		case "sendPhoto":
			cfg := tgbotapi.NewPhoto(chatID, tgbotapi.FileReader{Name: fileName, Reader: body})
			cfg.Caption, cfg.ReplyToMessageID, cfg.AllowSendingWithoutReply = caption, reply, true
			_, err := b.api.Send(cfg)
			return err
		case "sendAudio":
			cfg := tgbotapi.NewAudio(chatID, tgbotapi.FileReader{Name: fileName, Reader: body})
			cfg.Caption, cfg.ReplyToMessageID, cfg.AllowSendingWithoutReply, cfg.Title = caption, reply, true, title
			_, err := b.api.Send(cfg)
			return err
		default:
			cfg := tgbotapi.NewDocument(chatID, tgbotapi.FileReader{Name: fileName, Reader: body})
			cfg.Caption, cfg.ReplyToMessageID, cfg.AllowSendingWithoutReply = caption, reply, true
			_, err := b.api.Send(cfg)
			return err
		}
	}
	params := tgbotapi.Params{
		"chat_id":           strconv.FormatInt(chatID, 10),
		"message_thread_id": strconv.Itoa(threadID),
	}
	if caption != "" {
		params["caption"] = caption
	}
	if title != "" {
		params["title"] = title
	}
	if reply > 0 {
		params["reply_to_message_id"] = strconv.Itoa(reply)
		params["allow_sending_without_reply"] = "true"
	}
	_, err := b.api.UploadFiles(endpoint, params, []tgbotapi.RequestFile{
		{
			Name: field,
			Data: tgbotapi.FileReader{Name: fileName, Reader: body},
		},
	})
	return err
}

// isPhoto reports whether the name is a picture type sendPhoto accepts.
func isPhoto(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp":
		return true
	}
	return false
}

// isAudio reports whether the name is an audio file best rendered inline via sendAudio.
func isAudio(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp3", ".m4a", ".wav", ".ogg", ".flac":
		return true
	}
	return false
}
