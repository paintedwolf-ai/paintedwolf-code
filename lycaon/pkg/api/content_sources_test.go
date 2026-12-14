package api

import "testing"

func TestHostContentSourceRegistry(t *testing.T) {
	t.Parallel()
	specs := AllHostContentSources()
	if len(specs) == 0 {
		t.Fatal("AllHostContentSources() returned empty slice")
	}
	seen := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		if spec.Source == "" {
			t.Fatal("declared host content source has empty name")
		}
		if _, dup := seen[spec.Source]; dup {
			t.Fatalf("duplicate host content source %q", spec.Source)
		}
		seen[spec.Source] = struct{}{}
		if !IsDeclaredHostContentSource(spec.Source) {
			t.Errorf("IsDeclaredHostContentSource(%q) = false, want true", spec.Source)
		}
		if got := HostContentSourceModelVisible(spec.Source); got != spec.ModelVisible {
			t.Errorf("HostContentSourceModelVisible(%q) = %v, want %v", spec.Source, got, spec.ModelVisible)
		}
	}
	// Mutating the returned copy must not alter the registry.
	specs[0].ModelVisible = !specs[0].ModelVisible
	if got := HostContentSourceModelVisible(specs[0].Source); got == specs[0].ModelVisible {
		t.Fatalf("mutating AllHostContentSources() copy affected registry for %q", specs[0].Source)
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
