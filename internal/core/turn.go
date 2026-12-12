package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/platform"
	"github.com/rshun/agent-bot/internal/risk"
	"github.com/rshun/agent-bot/internal/sandbox"
)

// noReply is what Codex answers with after reacting when there is nothing to add to the reaction.
const noReply = "[[NO_REPLY]]"

// beginTurn opens the MCP channel for one codex run. It returns the turn, the
// environment entries that hand its token to codex, and a function that ends the
// turn. With no MCP server it returns a nil turn, no env and a no-op end.
// The callbacks that make tools available (react, send_file) are set on the
// turn here as they are added; a tool whose callback is nil is not offered.
func (s *Service) beginTurn(in platform.Inbound, out platform.Replier, fileTools bool) (*actions.Turn, []string, func()) {
	return s.beginInteractiveTurn(context.Background(), in, out, fileTools, false, false, nil)
}

func (s *Service) beginInteractiveTurn(turnCtx context.Context, in platform.Inbound, out platform.Replier, fileTools, shellTools, interactive bool, getSessionID func() string) (*actions.Turn, []string, func()) {
	if s.Actions == nil {
		return nil, nil, func() {}
	}
	turn := &actions.Turn{}
	// Scheduled runs have no message to react to.
	if reactor, ok := out.(platform.Reactor); ok && in.MessageID != "" {
		turn.React = func(ctx context.Context, emoji string) error {
			err := reactor.React(ctx, in, emoji)
			var toolErr *actions.ToolError
			if err != nil && !errors.As(err, &toolErr) {
				// Error values can embed request URLs, so only the platform is logged.
				slog.Warn("reaction failed", "platform", in.Platform)
			}
			return err
		}
	}
	// Only a turn with file tools may send arbitrary allowed files; managed pronunciation and web
	// image tools write into MediaDir and are available whenever MediaDir is configured.
	if sender, ok := out.(platform.FileSender); ok {
		limit := sender.FileLimit()
		if fileTools && s.Sandbox != nil {
			policy, _ := s.effectivePolicy()
			turn.CheckFile = checkFile(policy, limit)
		}
		if s.MediaDir != "" {
			turn.Pronounce = s.pronounceCallback(limit)
			turn.FetchWebImage = s.fetchWebImageCallback(limit)
		}
	}
	if interactive {
		turn.Approve = func(reqCtx context.Context, req actions.ApprovalRequest) (actions.ApprovalDecision, error) {
			return s.requestTurnApproval(turnCtx, reqCtx, in, out, getSessionID, req)
		}
	}
	tokEnv, end := s.Actions.Begin(turn)
	envs := []string{tokEnv}
	if interactive {
		envs = append(envs, s.Actions.ApprovalEnv())
		if shellTools && strings.TrimSpace(s.RiskShimDir) != "" && s.canonicalEngineName() != "antigravity" {
			envs = append(envs, risk.PrependShimPathEnv(s.RiskShimDir, os.Getenv("PATH"))...)
		}
	}
	return turn, envs, end
}

// withTurn adds the channel fields for turn to opts.
func withTurn(opts engine.ReplyOptions, turn *actions.Turn, env []string) engine.ReplyOptions {
	if turn == nil {
		return opts
	}
	opts.Actions = true
	opts.React = turn.React != nil
	opts.SendFile = turn.CheckFile != nil
	opts.Pronounce = turn.Pronounce != nil
	opts.SendWebImage = turn.FetchWebImage != nil
	opts.OnIdleSuspender = turn.SetIdleSuspender
	opts.Env = engine.MergeEnv(opts.Env, env)
	return opts
}

// maxCaption is the longest caption Telegram accepts; Discord takes more.
const maxCaption = 1024

const errTooBig = "文件超过这个平台的大小上限。"

// checkFile returns the queue-time check for send_file. Its errors are fixed texts that are safe
// to show to Codex.
func checkFile(policy sandbox.Policy, limit int64) func(string) (actions.File, error) {
	return func(path string) (actions.File, error) {
		real, size, err := policy.CheckSendable(path)
		if err != nil {
			return actions.File{}, &actions.ToolError{Msg: err.Error()}
		}
		if size > limit {
			return actions.File{}, &actions.ToolError{Msg: errTooBig}
		}
		return actions.File{Path: real, Name: filepath.Base(real), Size: size}, nil
	}
}

// flushFiles sends the files a turn queued, in call order, each quoting replyTo (empty for none).
// It runs after the answer has been shown. A file that cannot be sent gets a short note without
// the error text, and the remaining files still go out. Nothing is sent to a replier that cannot
// send files.
func (s *Service) flushFiles(ctx context.Context, out platform.Replier, chatID, replyTo string, files []actions.File) {
	sender, ok := out.(platform.FileSender)
	if !ok || len(files) == 0 {
		return
	}
	limit := sender.FileLimit()
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		path := f.Path
		if allowed, reason := s.auditImageBeforeSend(ctx, path, f.Name); !allowed {
			s.send(ctx, out, chatID, reason)
			continue
		}
		file := platform.OutFile{
			Name:       f.Name,
			Caption:    clipCaption(f.Caption),
			SourcePath: path,
			// Every open checks the file again on the descriptor it returns, so the bytes
			// sent are the bytes that passed the check, whatever happened to the path since.
			Open: func() (io.ReadCloser, int64, error) {
				r, size, err := s.openSendableFile(path)
				if err != nil {
					return nil, 0, err
				}
				if size > limit {
					r.Close()
					return nil, 0, errors.New(errTooBig)
				}
				// A file that grows after the check is cut at the size that was checked.
				return limited{Reader: io.LimitReader(r, size), Closer: r}, size, nil
			},
		}
		if err := sender.SendFile(ctx, chatID, replyTo, file); err != nil {
			slog.Error("send file failed", "chat", chatID, "err", safeErr(err))
			s.send(ctx, out, chatID, "文件 "+f.Name+" 发送失败。")
		}
	}
}

// clipCaption trims a caption and cuts it to maxCaption characters.
func clipCaption(caption string) string {
	caption = strings.TrimSpace(caption)
	if runes := []rune(caption); len(runes) > maxCaption {
		return strings.TrimSpace(string(runes[:maxCaption]))
	}
	return caption
}

// limited reads at most the bytes its Reader allows and closes the file behind it.
type limited struct {
	io.Reader
	io.Closer
}
