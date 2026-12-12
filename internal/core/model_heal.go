package core

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rshun/agent-bot/internal/engine"
	"github.com/rshun/agent-bot/internal/store"
)

const (
	// DefaultStartupModelProbeTimeout bounds how long startup waits for the backend CLI
	// to report its live default model before falling back to the built-in default.
	DefaultStartupModelProbeTimeout = 5 * time.Second

	modelHealProbeTimeout = 15 * time.Second
)

// ApplyPersistedDefaultModel restores a global default model previously saved via `/model all`
// from SQLite settings onto both eng and st. It returns the restored model and true when found.
func ApplyPersistedDefaultModel(ctx context.Context, eng engine.Engine, st *store.Store) (string, bool) {
	if st == nil {
		return "", false
	}
	saved, ok, err := st.Setting(ctx, "default_model")
	if err != nil || !ok {
		return "", false
	}
	saved = strings.TrimSpace(saved)
	if saved == "" || !engine.ValidModelName(saved) {
		return "", false
	}
	st.SetDefaultModel(saved)
	if dm, ok := eng.(engine.DefaultModelConfigurer); ok {
		dm.SetDefaultModel(saved)
	}
	return saved, true
}

// ResolveStartupDefaultModel queries eng.Models with a short timeout to discover the
// underlying CLI's current default model (Default -> Current -> Names[0]), synchronizes
// the resolved model to both eng and st, and smoothly falls back to fallback on failure.
func ResolveStartupDefaultModel(ctx context.Context, eng engine.Engine, st *store.Store, fallback string, timeout time.Duration) string {
	resolved := strings.TrimSpace(fallback)
	if eng != nil {
		if timeout <= 0 {
			timeout = DefaultStartupModelProbeTimeout
		}
		probeCtx, cancel := context.WithTimeout(ctx, timeout)
		list, err := eng.Models(probeCtx)
		cancel()
		if err != nil {
			slog.Warn("startup model probe failed; using fallback default model", "fallback", resolved, "err", safeErr(err))
		} else if picked := engine.PickDefaultModel(list); picked != "" {
			resolved = picked
		}
	}
	if resolved != "" {
		if dm, ok := eng.(engine.DefaultModelConfigurer); ok {
			dm.SetDefaultModel(resolved)
		}
		if st != nil {
			st.SetDefaultModel(resolved)
		}
	}
	return resolved
}

func formatModelHealedNotice(oldModel, newModel string) string {
	oldModel = strings.TrimSpace(oldModel)
	if oldModel == "" {
		return fmt.Sprintf("当前会话原模型已不可用，已自动切换至 %s。", newModel)
	}
	return fmt.Sprintf("原模型 %s 已下线或不可用，已自动切换至 %s。", oldModel, newModel)
}

// isModelUnavailableError reports whether err indicates the requested model does not exist,
// is unsupported, or has been deprecated/decommissioned—excluding transient rate-limit,
// quota, overload, auth, or cancellation failures.
func isModelUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, transient := range []string{
		"429", "529", "too many requests",
		"rate limit", "rate_limit", "ratelimit",
		"resource_exhausted", "resource exhausted",
		"quota", "insufficient_quota", "allowance exceeded",
		"credit limit", "usage limit", "usage_limit", "spending limit", "spending cap", "out of credits", "insufficient credits",
		"overloaded", "model_overloaded", "server_is_overloaded", "temporarily unavailable", "service unavailable", "try again", "capacity",
		"timed out", "timeout", "deadline exceeded", "context canceled", "request stopped",
		"unauthorized", "authentication",
	} {
		if strings.Contains(lower, transient) {
			return false
		}
	}
	for _, direct := range []string{
		"model_not_found",
		"model not found",
		"unknown model",
		"unsupported model",
		"invalid model",
		"invalid_model",
		"couldn't set model",
		"could not set model",
		"model_decommissioned",
		"decommissioned",
	} {
		if strings.Contains(lower, direct) {
			return true
		}
	}
	if !strings.Contains(lower, "model") {
		return false
	}
	for _, kw := range []string{
		"not found",
		"does not exist",
		"doesn't exist",
		"no such",
		"not supported",
		"unsupported",
		"deprecated",
		"retired",
		"sunset",
		"no longer available",
		"no longer supported",
		"not available",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func (s *Service) tryHealChatModel(ctx context.Context, plat, chatID, failedModel string) (string, bool) {
	if s.Engine == nil || ctx.Err() != nil {
		return "", false
	}
	probeCtx, cancel := context.WithTimeout(ctx, modelHealProbeTimeout)
	list, err := s.Engine.Models(probeCtx)
	cancel()
	if err != nil {
		slog.Warn("model self-heal probe failed", "chat", chatID, "old_model", failedModel, "err", safeErr(err))
		return "", false
	}
	replacement := engine.PickReplacementModel(list, failedModel)
	if replacement == "" {
		return "", false
	}
	if s.Store != nil {
		if err := s.Store.SetModel(ctx, plat, chatID, replacement); err != nil {
			slog.Warn("persist healed chat model failed", "chat", chatID, "new_model", replacement, "err", safeErr(err))
			return "", false
		}
		if strings.EqualFold(s.Store.DefaultModel(), failedModel) {
			s.Store.SetDefaultModel(replacement)
		}
	}
	if dm, ok := s.Engine.(engine.DefaultModelConfigurer); ok && strings.EqualFold(dm.DefaultModelName(), failedModel) {
		dm.SetDefaultModel(replacement)
	}
	slog.Info("self-healed unavailable chat model", "platform", plat, "chat", chatID, "from", failedModel, "to", replacement)
	return replacement, true
}
