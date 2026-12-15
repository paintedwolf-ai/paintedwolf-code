package api

import "testing"

func TestHostContentSourceRegistry(t *testing.T) {
	t.Parallel()
	seen := make(map[string]struct{})
	for source, visible := range HostContentSources() {
		if source == "" {
			t.Fatal("declared host content source has empty name")
		}
		if _, dup := seen[source]; dup {
			t.Fatalf("duplicate host content source %q", source)
		}
		seen[source] = struct{}{}
		wantVisible := source != ContentSourcePolicyFeedback
		if visible != wantVisible {
			t.Errorf("HostContentSources() visibility(%q) = %v, want %v", source, visible, wantVisible)
		}
		if got := HostContentSourceModelVisible(source); got != wantVisible {
			t.Errorf("HostContentSourceModelVisible(%q) = %v, want %v", source, got, wantVisible)
		}
	}
	if len(seen) == 0 {
		t.Fatal("HostContentSources() yielded no sources")
	}
	// Early break stops iteration cleanly.
	steps := 0
	for range HostContentSources() {
		steps++
		break
	}
	if steps != 1 {
		t.Fatalf("early break iterated %d times, want 1", steps)
	}
	// Undeclared and empty sources fail closed.
	for _, undeclared := range []string{"", "undeclared_host_source", "policy_feedback_v2"} {
		if HostContentSourceModelVisible(undeclared) {
			t.Errorf("HostContentSourceModelVisible(%q) = true, want false", undeclared)
		}
	}
	if HostContentSourceModelVisible(ContentSourcePolicyFeedback) {
		t.Fatalf("HostContentSourceModelVisible(%q) = true, want false", ContentSourcePolicyFeedback)
	}
}
