package api

import "testing"

func TestHostContentSourceRegistry(t *testing.T) {
	t.Parallel()
	sources := AllHostContentSources()
	if len(sources) == 0 {
		t.Fatal("AllHostContentSources() returned empty slice")
	}
	seen := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		if source == "" {
			t.Fatal("declared host content source has empty name")
		}
		if _, dup := seen[source]; dup {
			t.Fatalf("duplicate host content source %q", source)
		}
		seen[source] = struct{}{}
		if !IsDeclaredHostContentSource(source) {
			t.Errorf("IsDeclaredHostContentSource(%q) = false, want true", source)
		}
		wantVisible := source != ContentSourcePolicyFeedback
		if got := HostContentSourceModelVisible(source); got != wantVisible {
			t.Errorf("HostContentSourceModelVisible(%q) = %v, want %v", source, got, wantVisible)
		}
	}
	// Mutating the returned copy must not alter the registry.
	original := sources[0]
	sources[0] = "mutated_source"
	if !IsDeclaredHostContentSource(original) || IsDeclaredHostContentSource("mutated_source") {
		t.Fatalf("mutating AllHostContentSources() copy affected registry")
	}
	// Undeclared and empty sources fail closed.
	for _, undeclared := range []string{"", "undeclared_host_source", "policy_feedback_v2"} {
		if IsDeclaredHostContentSource(undeclared) {
			t.Errorf("IsDeclaredHostContentSource(%q) = true, want false", undeclared)
		}
		if HostContentSourceModelVisible(undeclared) {
			t.Errorf("HostContentSourceModelVisible(%q) = true, want false", undeclared)
		}
	}
	if HostContentSourceModelVisible(ContentSourcePolicyFeedback) {
		t.Fatalf("HostContentSourceModelVisible(%q) = true, want false", ContentSourcePolicyFeedback)
	}
}

func TestContentAuthorityIsInstruction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		authority ContentAuthority
		want      bool
	}{
		{ContentAuthoritySystem, true},
		{ContentAuthorityDeveloper, true},
		{ContentAuthorityUser, true},
		{ContentAuthorityNone, false},
		{ContentAuthorityUnknown, false},
		{ContentAuthority(""), false},
	} {
		if got := tc.authority.IsInstruction(); got != tc.want {
			t.Errorf("ContentAuthority(%q).IsInstruction() = %v, want %v", tc.authority, got, tc.want)
		}
	}
}
