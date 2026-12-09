package engine

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPickDefaultAndReplacementModel(t *testing.T) {
	list := ModelList{
		Default:   "gpt-6.2",
		Current:   "gpt-6.1",
		Names:     []string{"gpt-6.0", "gpt-6.1", "gpt-6.2"},
		Available: []string{"gpt-6.0", "gpt-6.1", "gpt-6.2"},
	}
	if got := PickDefaultModel(list); got != "gpt-6.2" {
		t.Fatalf("PickDefaultModel = %q, want gpt-6.2", got)
	}
	// Excluding Default picks Current.
	if got := PickReplacementModel(list, "gpt-6.2"); got != "gpt-6.1" {
		t.Fatalf("PickReplacementModel(exclude Default) = %q, want gpt-6.1", got)
	}
	// Same-only catalog returns empty string to prevent retry loop.
	sameOnly := ModelList{Default: "old-model", Current: "old-model", Names: []string{"old-model"}}
	if got := PickReplacementModel(sameOnly, "old-model"); got != "" {
		t.Fatalf("expected empty replacement when only same model exists, got %q", got)
	}
}

func TestMergeConfiguredModels(t *testing.T) {
	live := ModelList{
		Names: []string{"model-new-1", "model-new-2"},
	}
	merged := MergeConfiguredModels(live, []string{"model-custom"}, "model-old-static", []string{"model-fallback"}, nil)
	if merged.Default != "model-new-1" || merged.Current != "model-new-1" {
		t.Fatalf("unexpected live Default/Current: %+v", merged)
	}
	if slices.Contains(merged.Names, "model-old-static") || slices.Contains(merged.Names, "model-fallback") {
		t.Fatalf("static/fallback leaked into live Names: %v", merged.Names)
	}
	if !slices.Contains(merged.Names, "model-custom") {
		t.Fatalf("configured model missing: %v", merged.Names)
	}

	emptyMerged := MergeConfiguredModels(ModelList{}, nil, "model-old-static", []string{"model-fallback"}, nil)
	if emptyMerged.Default != "model-old-static" || !slices.Contains(emptyMerged.Names, "model-fallback") {
		t.Fatalf("unexpected fallback merge: %+v", emptyMerged)
	}
}

func TestValidModelNameProviderSlugs(t *testing.T) {
	valid := []string{
		"gpt-5.4",
		"deepseek/deepseek-chat",
		"anthropic/claude-sonnet-4-5#high",
		"google-vertex/claude-sonnet-4@20250514",
		"openrouter/~deepseek/deepseek-flash-latest",
		"ollama/qwen3:32b",
	}
	for _, name := range valid {
		if !ValidModelName(name) {
			t.Errorf("ValidModelName(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		"-m",
		"--model=foo",
		"/leading/slash",
		"trailing/slash/",
		"double//slash",
		"../traversal",
		"provider/../secret",
		".hidden",
		"bad space",
		"semi;colon",
	}
	for _, name := range invalid {
		if ValidModelName(name) {
			t.Errorf("ValidModelName(%q) = true, want false", name)
		}
	}
}

func TestActivityWatchdogExtendsOnOutputAndFiresOnIdleOrWall(t *testing.T) {
	// 1. Continuous activity keeps the run alive well beyond a single idleTimeout window.
	wd := NewActivityWatchdog(context.Background(), 2*time.Second, 80*time.Millisecond)
	defer wd.Stop()

	var dst bytes.Buffer
	w := wd.WrapWriter(&dst)
	for i := 0; i < 5; i++ {
		time.Sleep(30 * time.Millisecond)
		if _, err := w.Write([]byte("chunk\n")); err != nil {
			t.Fatal(err)
		}
		if wd.Context().Err() != nil {
			t.Fatalf("watchdog cancelled active stream prematurely at iter %d (cause=%v)", i, wd.Cause())
		}
	}
	// Once output stops, idle timeout triggers.
	select {
	case <-wd.Context().Done():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected idle watchdog cancellation after inactivity")
	}
	if wd.Cause() != TimeoutIdle {
		t.Fatalf("expected TimeoutIdle, got %v", wd.Cause())
	}

	// 2. Wall-clock timeout caps total duration even when stream stays active.
	wdWall := NewActivityWatchdog(context.Background(), 90*time.Millisecond, 500*time.Millisecond)
	defer wdWall.Stop()
	doneWall := make(chan struct{})
	go func() {
		defer close(doneWall)
		for {
			select {
			case <-wdWall.Context().Done():
				return
			case <-time.After(15 * time.Millisecond):
				wdWall.Touch()
			}
		}
	}()
	select {
	case <-doneWall:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected wall-clock watchdog cancellation")
	}
	if wdWall.Cause() != TimeoutWall {
		t.Fatalf("expected TimeoutWall, got %v", wdWall.Cause())
	}
}

func TestAppendNonInteractiveEnvAndTimeoutFormatting(t *testing.T) {
	env := AppendNonInteractiveEnv([]string{"PATH=/usr/bin", "CI=custom"})
	hasCustomCI := false
	hasGitPrompt := false
	for _, kv := range env {
		if kv == "CI=custom" {
			hasCustomCI = true
		}
		if kv == "GIT_TERMINAL_PROMPT=0" {
			hasGitPrompt = true
		}
	}
	if !hasCustomCI || !hasGitPrompt {
		t.Fatalf("unexpected non-interactive env: %v", env)
	}

	reIdle := &RunError{
		Message:      "Codex CLI idle timed out.",
		SessionID:    "sess-1",
		PartialText:  "已完成前半部分审计",
		TimedOut:     true,
		IdleTimedOut: true,
	}
	if !IsTimeout(reIdle) || !IsIdleTimeout(reIdle) {
		t.Fatal("expected IsTimeout and IsIdleTimeout == true")
	}
	msg := UserFacingFor(reIdle, "codex")
	if !strings.Contains(msg, "已完成前半部分审计") || !strings.Contains(msg, "长时间无新输出") || !strings.Contains(msg, "继续") {
		t.Fatalf("unexpected idle timeout user message: %q", msg)
	}
	if bare := UserFacingFor(context.DeadlineExceeded, "grok"); bare != "处理超时。请再发一次。" {
		t.Fatalf("bare DeadlineExceeded should keep legacy prompt, got %q", bare)
	}
}
