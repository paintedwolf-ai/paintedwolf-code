package llm

import (
	"testing"
)

func TestProviderEntryOfOmitsShippedDefaults(t *testing.T) {
	ship := ProviderEntry{
		ID:            "openai",
		Kind:          "openai",
		EndpointStyle: EndpointStyleURL,
		AmbientAuth:   "ambient-ship",
		LocalFree:     true,
		Platforms:     []string{"darwin", "linux"},
	}
	local := ProviderEntry{
		ID:                "my-openai",
		Kind:              "openai",
		BaseURL:           "https://api.example.com/v1",
		SecretScreenTrust: "api.example.com",
	}
	resolved, err := resolveLocalEntry(local, map[string]ProviderEntry{"openai": ship})
	if err != nil {
		t.Fatalf("resolveLocalEntry: %v", err)
	}
	if len(resolved.Platforms) != 2 || resolved.AmbientAuth != "ambient-ship" || !resolved.LocalFree {
		t.Fatalf("resolved entry did not inherit shipped defaults: %+v", resolved)
	}
	saved := ProviderEntryOf(resolved)
	if len(saved.Platforms) != 0 {
		t.Fatalf("ProviderEntryOf copied shipped Platforms: %v", saved.Platforms)
	}
	if saved.AmbientAuth != "" {
		t.Fatalf("ProviderEntryOf copied shipped AmbientAuth: %q", saved.AmbientAuth)
	}
	if saved.LocalFree {
		t.Fatal("ProviderEntryOf copied shipped LocalFree")
	}
	if saved.EndpointStyle != "" {
		t.Fatalf("ProviderEntryOf copied shipped EndpointStyle: %q", saved.EndpointStyle)
	}
	if saved.SecretScreenTrust != "api.example.com" {
		t.Fatalf("ProviderEntryOf lost SecretScreenTrust: %q", saved.SecretScreenTrust)
	}
}
