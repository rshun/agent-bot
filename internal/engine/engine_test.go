package engine

import (
	"slices"
	"testing"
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
