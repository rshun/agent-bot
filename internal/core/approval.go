package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/actions"
	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/platform"
)

const defaultApprovalTimeout = 2 * time.Minute

type approvalReply struct {
	scope   string // "once", "session", or "deny"
	actorID string
}

type pendingApproval struct {
	id          string
	platform    string
	chatID      string
	requesterID string
	sessionID   string
	req         actions.ApprovalRequest
	ch          chan approvalReply
}

func (s *Service) approvalTimeout() time.Duration {
	if s.ApprovalTimeout > 0 {
		return s.ApprovalTimeout
	}
	return defaultApprovalTimeout
}

func newApprovalID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

func approvalChatKey(plat, chatID string) string {
	return strings.TrimSpace(plat) + "\x00" + strings.TrimSpace(chatID)
}

func normalizeApprovalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil && real != "" {
		p = real
	} else {
		dir := filepath.Dir(p)
		base := filepath.Base(p)
		if dir != "" && dir != p {
			if realDir, dErr := filepath.EvalSymlinks(dir); dErr == nil && realDir != "" {
				p = filepath.Join(realDir, base)
			}
		}
	}
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

func approvalScopeKey(req actions.ApprovalRequest) string {
	if req.Kind == "file_write" {
		clean := normalizeApprovalPath(req.Target)
		if clean == "" {
			return ""
		}
		return "write_dir:" + filepath.Dir(clean)
	}
	rule := strings.TrimSpace(req.Rule)
	if rule == "" {
		rule = "shell_high_risk"
	}
	return "shell:" + strings.ToLower(rule)
}

func (s *Service) isSessionApproved(plat, chatID string, req actions.ApprovalRequest) bool {
	s.approvalMu.Lock()
	defer s.approvalMu.Unlock()
	if len(s.sessionApprovals) == 0 {
		return false
	}
	grants := s.sessionApprovals[approvalChatKey(plat, chatID)]
	if len(grants) == 0 {
		return false
	}
	if req.Kind == "file_write" {
		targetClean := normalizeApprovalPath(req.Target)
		if targetClean == "" {
			return false
		}
		for k := range grants {
			dir, ok := strings.CutPrefix(k, "write_dir:")
			if !ok || dir == "" {
				continue
			}
			rel, err := filepath.Rel(dir, targetClean)
			if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
				return true
			}
		}
		return false
	}
	key := approvalScopeKey(req)
	return key != "" && grants[key]
}

func (s *Service) grantSessionApproval(plat, chatID string, req actions.ApprovalRequest) {
	key := approvalScopeKey(req)
	if key == "" {
		return
	}
	chatKey := approvalChatKey(plat, chatID)
	s.approvalMu.Lock()
	defer s.approvalMu.Unlock()
	if s.sessionApprovals == nil {
		s.sessionApprovals = make(map[string]map[string]bool)
	}
	if s.sessionApprovals[chatKey] == nil {
		s.sessionApprovals[chatKey] = make(map[string]bool)
	}
	s.sessionApprovals[chatKey][key] = true
}

func (s *Service) clearSessionApprovals(plat, chatID string) {
	chatKey := approvalChatKey(plat, chatID)
	s.approvalMu.Lock()
	if s.sessionApprovals != nil {
		delete(s.sessionApprovals, chatKey)
	}
	s.approvalMu.Unlock()
}

func approvalButtons(id string) [][]platform.Button {
	return [][]platform.Button{{
		{Label: "✅ 允许一次", Command: fmt.Sprintf("/approve %s once", id), Style: platform.ButtonSuccess},
		{Label: "🔓 本会话允许", Command: fmt.Sprintf("/approve %s session", id), Style: platform.ButtonPrimary},
		{Label: "❌ 拒绝", Command: fmt.Sprintf("/approve %s deny", id), Style: platform.ButtonDanger},
	}}
}

func approvalTargetDisplay(req actions.ApprovalRequest) string {
	raw := strings.TrimSpace(req.Command)
	if raw == "" {
		raw = strings.TrimSpace(req.Target)
	}
	if raw == "" {
		raw = strings.TrimSpace(req.Summary)
	}
	return clipAuditRunes(engine.RedactSensitive(raw), 240)
}

func (s *Service) requestTurnApproval(turnCtx context.Context, reqCtx context.Context, in platform.Inbound, out platform.Replier, getSessionID func() string, req actions.ApprovalRequest) (actions.ApprovalDecision, error) {
	sid := ""
	if getSessionID != nil {
		sid = getSessionID()
	}
	targetDisp := approvalTargetDisplay(req)
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		if req.Kind == "file_write" {
			summary = "写入未授权目录文件"
		} else {
			summary = "执行高风险命令"
		}
	}

	if s.isSessionApproved(in.Platform, in.ChatID, req) {
		s.recordAudit(turnCtx, in, sid, "approval", "approved_by_session_cache", targetDisp, summary)
		return actions.ApprovalDecision{Allowed: true, Scope: "session"}, nil
	}

	deliverOut := durableAsyncReplier(out)
	if deliverOut == nil && s.Senders != nil {
		deliverOut = s.Senders[in.Platform]
	}
	if deliverOut == nil || in.ChatID == "" {
		s.recordAudit(turnCtx, in, sid, "approval", "denied_no_channel", targetDisp, summary)
		return actions.ApprovalDecision{
			Allowed: false,
			Scope:   "deny",
			Reason:  "无法发送聊天审批卡片，已自动安全拦截",
		}, nil
	}

	id := newApprovalID()
	pending := &pendingApproval{
		id:          id,
		platform:    in.Platform,
		chatID:      in.ChatID,
		requesterID: in.UserID,
		sessionID:   sid,
		req:         req,
		ch:          make(chan approvalReply, 1),
	}
	s.approvalMu.Lock()
	if s.pendingApprovals == nil {
		s.pendingApprovals = make(map[string]*pendingApproval)
	}
	s.pendingApprovals[id] = pending
	s.approvalMu.Unlock()

	defer func() {
		s.approvalMu.Lock()
		delete(s.pendingApprovals, id)
		s.approvalMu.Unlock()
	}()

	waitDur := s.approvalTimeout()
	waitSec := int(waitDur.Round(time.Second) / time.Second)
	if waitSec < 1 {
		waitSec = 1
	}

	labelKind := "命令内容"
	if req.Kind == "file_write" {
		labelKind = "目标路径"
	}

	var card strings.Builder
	fmt.Fprintf(&card, "🛡️ 高风险操作待确认（#%s）\n", id)
	fmt.Fprintf(&card, "- 风险类型：%s\n", engine.RedactSensitive(summary))
	fmt.Fprintf(&card, "- %s：`%s`\n", labelKind, targetDisp)
	fmt.Fprintf(&card, "- 超时保护：%d 秒内未确认将自动拒绝拦截", waitSec)

	btns := approvalButtons(id)
	sendCtx, sendCancel := context.WithTimeout(context.WithoutCancel(turnCtx), 15*time.Second)
	if br, ok := deliverOut.(platform.ButtonReplier); ok {
		s.sendWithButtons(sendCtx, br, deliverOut, in.ChatID, card.String(), btns)
	} else {
		fmt.Fprintf(&card, "\n\n请回复：`/approve %s once`（允许一次）、`/approve %s session`（本会话允许）或 `/approve %s deny`（拒绝）", id, id, id)
		s.send(sendCtx, deliverOut, in.ChatID, card.String())
	}
	sendCancel()

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case ans := <-pending.ch:
		switch ans.scope {
		case "session":
			s.grantSessionApproval(in.Platform, in.ChatID, req)
			s.recordAudit(turnCtx, in, sid, "approval", "approved_session", targetDisp, fmt.Sprintf("by=%s %s", ans.actorID, summary))
			return actions.ApprovalDecision{Allowed: true, Scope: "session"}, nil
		case "once":
			s.recordAudit(turnCtx, in, sid, "approval", "approved_once", targetDisp, fmt.Sprintf("by=%s %s", ans.actorID, summary))
			return actions.ApprovalDecision{Allowed: true, Scope: "once"}, nil
		default:
			s.recordAudit(turnCtx, in, sid, "approval", "denied_user", targetDisp, fmt.Sprintf("by=%s %s", ans.actorID, summary))
			return actions.ApprovalDecision{Allowed: false, Scope: "deny", Reason: "用户已拒绝该高风险操作"}, nil
		}

	case <-timer.C:
		s.recordAudit(turnCtx, in, sid, "approval", "denied_timeout", targetDisp, summary)
		noticeCtx, noticeCancel := context.WithTimeout(context.WithoutCancel(turnCtx), 10*time.Second)
		s.send(noticeCtx, deliverOut, in.ChatID, fmt.Sprintf("⏱️ 审批 #%s 等待超时，已自动拦截该高风险操作。", id))
		noticeCancel()
		return actions.ApprovalDecision{Allowed: false, Scope: "deny", Reason: "审批等待超时，已自动安全拦截"}, nil

	case <-turnCtx.Done():
		s.recordAudit(turnCtx, in, sid, "approval", "denied_cancelled", targetDisp, summary)
		return actions.ApprovalDecision{Allowed: false, Scope: "deny", Reason: "对话任务已中止"}, nil

	case <-reqCtx.Done():
		s.recordAudit(turnCtx, in, sid, "approval", "denied_disconnected", targetDisp, summary)
		return actions.ApprovalDecision{Allowed: false, Scope: "deny", Reason: "审批连接已中断"}, nil
	}
}

func parseApprovalDecisionToken(tok string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case "once", "allow", "yes", "ok", "1":
		return "once", true
	case "session", "always", "chat":
		return "session", true
	case "deny", "reject", "no", "cancel", "0":
		return "deny", true
	default:
		return "", false
	}
}

// tryHandleApprovalInbound intercepts `/approve <id> <once|session|deny>` BEFORE lane queueing
// so clicking an approval button while a CLI turn holds the chat lane never deadlocks.
func (s *Service) tryHandleApprovalInbound(ctx context.Context, in platform.Inbound, out platform.Replier) bool {
	if len(in.Images) > 0 || len(in.Files) > 0 || len(in.Voices) > 0 {
		return false
	}
	cmd, targetBot, arg, ok := parseScopedCommand(in.Text)
	if !ok || cmd != "/approve" {
		return false
	}
	if in.IsGroup && s.commandTargetsAnotherBot(in.Platform, targetBot) {
		return true
	}

	fields := strings.Fields(arg)
	if len(fields) != 2 {
		if !in.IsGroup || in.DirectBotCallback || targetBot != "" {
			s.send(ctx, out, in.ChatID, "用法：`/approve <审批编号> <once|session|deny>`")
		}
		return true
	}
	id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(fields[0]), "#"))
	scope, validScope := parseApprovalDecisionToken(fields[1])
	if !validScope {
		if !in.IsGroup || in.DirectBotCallback || targetBot != "" {
			s.send(ctx, out, in.ChatID, "审批动作仅支持 `once`（允许一次）、`session`（本会话允许）或 `deny`（拒绝）。")
		}
		return true
	}

	s.approvalMu.Lock()
	pending, exists := s.pendingApprovals[id]
	if !exists || pending.platform != in.Platform {
		s.approvalMu.Unlock()
		// In multi-bot groups, an untargeted `/approve` text message may belong to a sibling bot instance.
		if !in.IsGroup || in.DirectBotCallback || targetBot != "" {
			s.send(ctx, out, in.ChatID, fmt.Sprintf("审批请求 #%s 已处理或已过期。", id))
		}
		return true
	}

	authorized := (pending.requesterID != "" && in.UserID != "" && in.UserID == pending.requesterID) || s.isAdminInbound(in)
	if !authorized {
		s.approvalMu.Unlock()
		s.send(ctx, out, in.ChatID, "仅发起该操作的对话用户或管理员可确认此审批。")
		return true
	}
	delete(s.pendingApprovals, id)
	s.approvalMu.Unlock()

	select {
	case pending.ch <- approvalReply{scope: scope, actorID: in.UserID}:
	default:
	}

	summary := strings.TrimSpace(pending.req.Summary)
	if summary == "" {
		summary = pending.req.Rule
	}
	switch scope {
	case "once":
		s.send(ctx, out, in.ChatID, fmt.Sprintf("✅ 已允许一次（#%s · %s），正在继续执行…", id, summary))
	case "session":
		s.send(ctx, out, in.ChatID, fmt.Sprintf("🔓 已在当前会话放行同类操作（#%s · %s），正在继续执行…", id, summary))
	default:
		s.send(ctx, out, in.ChatID, fmt.Sprintf("❌ 已拒绝并拦截该操作（#%s · %s）。", id, summary))
	}
	return true
}
