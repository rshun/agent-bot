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
	defaultModelCooldown  = 5 * time.Minute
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
		"rate limit", "rate_limit", "ratelimit",
		"quota", "credit limit", "usage limit", "spending limit", "spending cap", "out of credits",
		"overloaded", "temporarily unavailable", "service unavailable", "try again",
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

func formatModelFallbackNotice(primaryModel, usedModel string) string {
	primaryModel = strings.TrimSpace(primaryModel)
	usedModel = strings.TrimSpace(usedModel)
	if primaryModel == "" || strings.EqualFold(primaryModel, usedModel) {
		return fmt.Sprintf("⚡ 主模型触发限流或额度限制，本轮已自动切换备用模型 %s 完成回复。", usedModel)
	}
	return fmt.Sprintf("⚡ 主模型 %s 触发限流或额度限制，本轮已自动切换备用模型 %s 完成回复。", primaryModel, usedModel)
}

// isRateLimitOrQuotaError reports whether err indicates an HTTP 429/529 rate limit,
// quota/credit exhaustion, or temporary model capacity overload suitable for automatic
// fallback to a backup model without permanently altering the chat's primary model.
func isRateLimitOrQuotaError(err error) bool {
	if err == nil || engine.IsTimeout(err) {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, cancelOrAuth := range []string{
		"context canceled", "request stopped", "deadline exceeded", "timed out",
		"unauthorized", "authentication", "invalid api key", "invalid_api_key",
	} {
		if strings.Contains(lower, cancelOrAuth) {
			return false
		}
	}
	for _, kw := range []string{
		"429", "529", "too many requests",
		"rate limit", "rate_limit", "ratelimit",
		"resource_exhausted", "resource exhausted",
		"quota exceeded", "quota_exceeded", "insufficient_quota", "quota limit",
		"usage limit", "usage_limit", "allowance exceeded",
		"credit limit", "spending limit", "spending cap", "out of credits", "insufficient credits",
		"overloaded", "model_overloaded", "server_is_overloaded",
		"temporarily unavailable", "capacity",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func parseFallbackModelTokens(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；' || r == ' ' || r == '\t' || r == '\n'
	})
	seen := make(map[string]bool, len(parts))
	var out []string
	for _, p := range parts {
		m := strings.TrimSpace(p)
		if m == "" {
			continue
		}
		key := strings.ToLower(m)
		if !seen[key] {
			seen[key] = true
			out = append(out, m)
		}
	}
	return out
}

func (s *Service) fallbackModels(ctx context.Context) []string {
	if s.Store != nil {
		if val, ok, err := s.Store.Setting(ctx, "fallback_models"); err == nil && ok {
			return parseFallbackModelTokens(val)
		}
	}
	var out []string
	seen := make(map[string]bool, len(s.FallbackModels))
	for _, m := range s.FallbackModels {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		key := strings.ToLower(m)
		if !seen[key] {
			seen[key] = true
			out = append(out, m)
		}
	}
	return out
}

func (s *Service) modelCooldownDuration() time.Duration {
	if s.ModelCooldown > 0 {
		return s.ModelCooldown
	}
	return defaultModelCooldown
}

func (s *Service) markModelCooldown(model string) {
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return
	}
	until := s.now().Add(s.modelCooldownDuration())
	s.mu.Lock()
	if s.modelCooldowns == nil {
		s.modelCooldowns = make(map[string]time.Time)
	}
	s.modelCooldowns[key] = until
	s.mu.Unlock()
}

func (s *Service) clearModelCooldown(model string) {
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return
	}
	s.mu.Lock()
	if s.modelCooldowns != nil {
		delete(s.modelCooldowns, key)
	}
	s.mu.Unlock()
}

func (s *Service) isModelCoolingDown(model string) bool {
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return false
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.modelCooldowns[key]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(s.modelCooldowns, key)
		return false
	}
	return true
}

// planModelCandidates orders [primary, fallbacks...] with non-cooling models first
// and currently cooling-down models appended at the tail as a last resort.
func (s *Service) planModelCandidates(ctx context.Context, primary string) []string {
	primary = strings.TrimSpace(primary)
	raw := make([]string, 0, 1+len(s.FallbackModels))
	if primary != "" {
		raw = append(raw, primary)
	}
	raw = append(raw, s.fallbackModels(ctx)...)

	seen := make(map[string]bool, len(raw))
	var ready, cooling []string
	for _, m := range raw {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		key := strings.ToLower(m)
		if seen[key] {
			continue
		}
		seen[key] = true
		if s.isModelCoolingDown(m) {
			cooling = append(cooling, m)
		} else {
			ready = append(ready, m)
		}
	}
	return append(ready, cooling...)
}
