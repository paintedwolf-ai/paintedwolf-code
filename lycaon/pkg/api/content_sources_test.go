package api

import "testing"

func TestHostContentSourcesAreUniqueAndFailClosed(t *testing.T) {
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
		if got := HostContentSourceModelVisible(source); got != visible {
			t.Errorf("HostContentSourceModelVisible(%q) = %v, declared %v", source, got, visible)
		}
	}
	if len(seen) == 0 {
		t.Fatal("HostContentSources() yielded no sources")
	}
	for _, undeclared := range []string{"", "undeclared_host_source"} {
		if HostContentSourceModelVisible(undeclared) {
			t.Errorf("HostContentSourceModelVisible(%q) = true, want false", undeclared)
		}
	}
}
