package platform

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Canonical platform identifiers stored with each chat, session, and task.
	Telegram = "telegram"
	Discord  = "discord"
	Slack    = "slack"
	Feishu   = "feishu"
	DingTalk = "dingtalk"
	Desktop  = "desktop"
)

// Inbound is one user message from Telegram or Discord.
type Inbound struct {
	Platform  string
	ChatID    string
	MessageID string
	UserID    string
	// Text is the message text, or the caption when the message carries images or files.
	Text string
	// ReplyToText is the text of the message the user quoted when replying, if any.
	ReplyToText string
	// TextMessage is true when the message has text, images or files; it is false for voice notes
	// and other payloads the bot cannot use.
	TextMessage bool
	// Images are the pictures of the message, at most MaxImages.
	Images []Image
	// Files are non-image document attachments of the message, at most MaxFiles.
	Files []Attachment
	// Voices are voice notes or audio clips attached to the message, at most MaxVoices.
	Voices []Attachment
	// IsGroup is true when the message comes from a Telegram group/supergroup or Discord guild channel.
	IsGroup bool
	// ThreadID identifies a sub-conversation topic or thread inside a group/channel
	// (e.g. Telegram forum message_thread_id, Slack thread_ts, Feishu root_id/thread_id).
	ThreadID string
	// TopicName is the human-readable forum topic or thread title when reported by the platform.
	TopicName string
	// ChatTitle is the human-readable group, guild, or channel title when reported by the platform.
	ChatTitle string
	// ParentChatID holds the parent guild channel or group ID when ChatID itself is a sub-channel/thread
	// (e.g. Discord thread channels) or after ChatID has been scoped with TopicSeparator.
	ParentChatID string
	// SenderName is the display name or username of the human sender.
	SenderName string
	// Mentions lists @handles or user IDs mentioned (or replied-to bot handles) in the message.
	Mentions []string
	// DirectBotCallback is true when this inbound came from an inline button or slash interaction
	// owned specifically by this bot instance.
	DirectBotCallback bool
	// Skipped is true when the message also carried unsupported media, or more attachments than
	// MaxImages / MaxFiles.
	Skipped bool
}

// TopicSeparator joins a physical group/channel ID and a topic/thread ID into a scoped conversation key.
const TopicSeparator = "#topic:"

// FormatScopedChatID combines chatID and threadID into "<chatID>#topic:<threadID>" when threadID is non-empty.
// If chatID already carries TopicSeparator or threadID is empty, chatID is returned trimmed.
func FormatScopedChatID(chatID, threadID string) string {
	chatID = strings.TrimSpace(chatID)
	threadID = strings.TrimSpace(threadID)
	if chatID == "" || threadID == "" || strings.Contains(chatID, TopicSeparator) {
		return chatID
	}
	return chatID + TopicSeparator + threadID
}

// SplitScopedChatID separates "<chatID>#topic:<threadID>" back into physical chatID and threadID.
func SplitScopedChatID(scoped string) (chatID, threadID string) {
	scoped = strings.TrimSpace(scoped)
	base, thread, ok := strings.Cut(scoped, TopicSeparator)
	if !ok {
		return scoped, ""
	}
	return strings.TrimSpace(base), strings.TrimSpace(thread)
}

// ScopedChatID returns the topic-scoped conversation ID when ThreadID is set, or ChatID otherwise.
func (in Inbound) ScopedChatID() string {
	return FormatScopedChatID(in.ChatID, in.ThreadID)
}

// PhysicalChatID returns the underlying platform group/channel/DM ID without any "#topic:" suffix.
func (in Inbound) PhysicalChatID() string {
	base, _ := SplitScopedChatID(in.ChatID)
	return base
}

const (
	// MaxImages is the most images taken from one message; the rest count as skipped.
	MaxImages = 10
	// MaxImageBytes is the largest single image the bot accepts.
	MaxImageBytes = 10 << 20
	// MaxFiles is the most document attachments taken from one message; the rest count as skipped.
	MaxFiles = 5
	// MaxVoices is the most voice/audio attachments taken from one message.
	MaxVoices = 2
	// MaxFileBytes is the largest single uploaded document the bot accepts (20MB matches Telegram Bot API).
	MaxFileBytes = 20 << 20
)

// ErrImageTooLarge is returned by an Image Load when the picture is over MaxImageBytes.
var ErrImageTooLarge = errors.New("image too large")

// ErrFileTooLarge is returned by an Attachment Load when the file is over MaxFileBytes.
var ErrFileTooLarge = errors.New("file too large")

// Image is a picture attached to a message. Nothing is downloaded until Load is called, and
// the caller calls it only for messages from allowed users.
type Image struct {
	MIME, Name string
	// Size is the size the platform declared, 0 when unknown.
	Size int64
	// Load downloads the picture. Its errors never contain the download URL, which can hold a
	// bot token, so they are safe to log.
	Load func(ctx context.Context) ([]byte, error)
}

// Attachment is a non-image document attached to a message. Nothing is downloaded until Load is called.
type Attachment struct {
	MIME, Name string
	Size       int64
	Load       func(ctx context.Context) ([]byte, error)
}

// ReadImage reads a downloaded picture, stopping one byte after the limit.
func ReadImage(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxImageBytes {
		return nil, ErrImageTooLarge
	}
	return data, nil
}

// ReadAttachment reads a downloaded document, stopping one byte after MaxFileBytes.
func ReadAttachment(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxFileBytes {
		return nil, ErrFileTooLarge
	}
	return data, nil
}

// ImageMIME returns the canonical image type Codex takes for a stated content type, or "" when
// it is not one of them. Parameters and case are ignored; the non-standard "image/jpg" that
// some clients send counts as JPEG.
func ImageMIME(contentType string) string {
	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch mime {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return mime
	case "image/jpg":
		return "image/jpeg"
	}
	return ""
}

// ImageMIMEByName returns the image type Codex takes for a file name's extension, or "" when
// the extension is not one of them. It is only for attachments that state no type.
func ImageMIMEByName(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	}
	return ""
}

// IsVoiceMIME reports whether a stated MIME type or file extension is a supported voice/audio clip.
func IsVoiceMIME(contentType, name string) bool {
	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch mime {
	case "audio/ogg", "application/ogg", "audio/opus",
		"audio/mpeg", "audio/mp3",
		"audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac",
		"audio/wav", "audio/x-wav", "audio/wave",
		"audio/webm", "audio/flac":
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".ogg", ".oga", ".opus", ".mp3", ".m4a", ".wav", ".flac", ".aac":
		return true
	}
	return false
}

// Replier sends a message back to the chat that produced an inbound message.
type Replier interface {
	Send(ctx context.Context, chatID, text string) error
}

// Receipt marks an accepted message without sending a separate text reply.
type Receipt interface {
	MarkReceived(ctx context.Context, in Inbound) error
}

// Reactor lets a replier put an emoji reaction on a user's message.
// React returns an *actions.ToolError for input the platform cannot use, whose text is safe to
// show to Codex; any other error is a platform failure and must not be shown.
type Reactor interface {
	React(ctx context.Context, in Inbound, emoji string) error
}

// Progress lets a replier show an editable "working" message for one inbound message.
type Progress interface {
	StartProgress(ctx context.Context, in Inbound, text string) (ProgressHandle, error)
}

// ProgressPolicy is optionally implemented by platforms whose progress cadence differs
// from rate-limited chat platforms. Interval == 0 disables throttling for real-time updates.
type ProgressPolicy interface {
	ProgressPolicy() (eager bool, interval time.Duration)
}

// ProgressHandle controls one progress message. Core ends it with exactly one of Finish or Delete.
type ProgressHandle interface {
	Update(ctx context.Context, text string) error
	// Finish 把进度消息改成第一段，其余段落新发并引用原消息。编辑失败时自己改为全部新发，只有新发也失败才返回错误。
	Finish(ctx context.Context, text string) error
	Delete(ctx context.Context) error
}

// OutFile is one file to send to a chat. The file is read through Open instead of a path, so
// the bytes sent are the bytes that were checked.
type OutFile struct {
	// Name is the file name shown in the chat.
	Name string
	// Caption is text shown with the file; the platform may refuse one that is too long.
	Caption string
	// SourcePath is the validated local path of the file when available (optional metadata for local adapters).
	SourcePath string
	// Open returns a freshly validated reader and its size. Each call re-checks the file and
	// must be closed by the caller; a platform that retries a different way opens it again.
	Open func() (io.ReadCloser, int64, error)
}

// FileSender lets a replier send files to a chat.
// replyTo is the message to quote, or empty to send without quoting.
type FileSender interface {
	SendFile(ctx context.Context, chatID, replyTo string, f OutFile) error
	// FileLimit is the largest file in bytes the platform accepts.
	FileLimit() int64
}

// DMOpener opens or resolves a direct-message channel ID for a user ID on platforms
// (such as Discord) where DM channel IDs differ from user IDs.
type DMOpener interface {
	OpenDM(ctx context.Context, userID string) (string, error)
}

// DMChannelChecker is optionally implemented by platforms (such as Discord) where private DM
// channel IDs and guild channel IDs share the same numeric format.
type DMChannelChecker interface {
	IsDMChannel(ctx context.Context, chatID string) (bool, error)
}

// ButtonStyle controls the visual style of an inline button on platforms that support colors (e.g. Discord).
type ButtonStyle int

const (
	ButtonSecondary ButtonStyle = iota
	ButtonPrimary
	ButtonSuccess
	ButtonDanger
)

// Button is one interactive inline button attached below a bot message.
// Command is the exact bot command string (such as "/model gpt-5.4" or "/task run 1")
// dispatched when the user clicks the button.
type Button struct {
	Label   string
	Command string
	Style   ButtonStyle
}

// ButtonReplier is an optional extension implemented by repliers that can attach interactive buttons.
type ButtonReplier interface {
	SendWithButtons(ctx context.Context, chatID, text string, rows [][]Button) error
}

// ButtonEditor is an optional extension implemented by callback repliers that can update an
// existing bot message in place (e.g. toggling multi-select buttons without sending new messages).
type ButtonEditor interface {
	EditWithButtons(ctx context.Context, chatID, text string, rows [][]Button) error
}

// ChannelInfo describes a discovered group chat, guild channel, or forum topic.
type ChannelInfo struct {
	Platform     string
	ChatID       string
	ThreadID     string
	ChatTitle    string
	TopicName    string
	ParentChatID string
}

// ChannelLister is an optional extension implemented by platforms that can enumerate or inspect
// accessible group chats, channels, or forum topics for scheduled task delivery.
type ChannelLister interface {
	ListChannels(ctx context.Context, allowedGroupIDs []string) ([]ChannelInfo, error)
}

// AsyncReplierProvider is optionally implemented by short-lived interaction repliers
// (such as Discord slash-command webhooks) to provide a durable non-ephemeral replier
// for asynchronous background task notifications.
type AsyncReplierProvider interface {
	AsyncReplier() Replier
}
