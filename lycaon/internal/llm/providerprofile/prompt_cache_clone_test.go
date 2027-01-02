package providerprofile

import (
	"testing"
	"time"
)

func TestClonePromptCacheRulesDeepCopiesPointerFields(t *testing.T) {
	mode := PromptCacheExplicitBreakpoints
	marker := PromptCacheMarkerBreakpoint
	retention := "5m"
	lifetime := PromptCacheLifetime{Standing: CacheDuration(5 * time.Minute), History: CacheDuration(5 * time.Minute)}
	coldAfter := CacheDuration(10 * time.Minute)
	bridge := PromptCacheBridge{MaxSlots: 4, Lookback: 20}
	minPrefix := PrefixMinimum{Tokens: 1024}

	orig := []PromptCacheRule{{
		Profiles:        []string{"anthropic"},
		Models:          []string{"claude-sonnet"},
		Mode:            &mode,
		Marker:          &marker,
		Retention:       &retention,
		Lifetime:        &lifetime,
		ColdAfter:       &coldAfter,
		Bridge:          &bridge,
		MinPrefixTokens: &minPrefix,
	}}
	cloned := ClonePromptCacheRules(orig)

	// Mutate every pointer target in the caller's slice after cloning.
	mode = PromptCacheNone
	marker = ""
	retention = "1h"
	lifetime = PromptCacheLifetime{Standing: CacheDuration(time.Hour), History: CacheDuration(time.Hour)}
	coldAfter = CacheDuration(time.Hour)
	bridge.MaxSlots = 99
	minPrefix = PrefixMinimum{Tokens: 9999}

	got := cloned[0]
	if got.Mode == nil || *got.Mode != PromptCacheExplicitBreakpoints {
		t.Fatalf("Mode mutated through shared pointer: %v", got.Mode)
	}
	if got.Marker == nil || *got.Marker != PromptCacheMarkerBreakpoint {
		t.Fatalf("Marker mutated through shared pointer: %v", got.Marker)
	}
	if got.Retention == nil || *got.Retention != "5m" {
		t.Fatalf("Retention mutated through shared pointer: %v", got.Retention)
	}
	if got.Lifetime == nil || got.Lifetime.Standing != CacheDuration(5*time.Minute) {
		t.Fatalf("Lifetime mutated through shared pointer: %v", got.Lifetime)
	}
	if got.ColdAfter == nil || *got.ColdAfter != CacheDuration(10*time.Minute) {
		t.Fatalf("ColdAfter mutated through shared pointer: %v", got.ColdAfter)
	}
	if got.Bridge == nil || got.Bridge.MaxSlots != 4 {
		t.Fatalf("Bridge mutated through shared pointer: %+v", got.Bridge)
	}
	if got.MinPrefixTokens == nil || got.MinPrefixTokens.Tokens != 1024 {
		t.Fatalf("MinPrefixTokens mutated through shared pointer: %v", got.MinPrefixTokens)
	}
}
