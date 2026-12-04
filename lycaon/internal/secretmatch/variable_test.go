package secretmatch

import (
	"strings"
	"testing"
)

func TestDeriveSecretVariableName(t *testing.T) {
	cases := []struct {
		label string
		want  string
	}{
		{"Grafana admin password", "GRAFANA_ADMIN_PASSWORD"},
		{"  api-key / prod!!  ", "API_KEY_PROD"},
		{"2fa token", "_2FA_TOKEN"},
		{"!!!---***", "SECRET"},
		{"日本語パスワード", "SECRET"},
		{"café key", "CAF_KEY"},
		{strings.Repeat("a", 80), strings.Repeat("A", 64)},
		{"9" + strings.Repeat("a", 70), "_" + "9" + strings.Repeat("A", 62)},
	}
	for _, tc := range cases {
		if got := DeriveSecretVariableName(tc.label); got != tc.want {
			t.Errorf("DeriveSecretVariableName(%q) = %q, want %q", tc.label, got, tc.want)
		}
	}
}

func TestDeriveUniqueSecretVariableName(t *testing.T) {
	used := map[string]bool{"GRAFANA_ADMIN_PASSWORD": true}
	got, suffixed := DeriveUniqueSecretVariableName("Grafana admin password", func(s string) bool { return used[s] })
	if !suffixed || got != "GRAFANA_ADMIN_PASSWORD_2" {
		t.Fatalf("got (%q, %v), want (GRAFANA_ADMIN_PASSWORD_2, true)", got, suffixed)
	}
	longLabel := strings.Repeat("x", 80)
	longBase := strings.Repeat("X", 64)
	used[longBase] = true
	got, suffixed = DeriveUniqueSecretVariableName(longLabel, func(s string) bool { return used[s] })
	if !suffixed || len(got) != 64 || !strings.HasSuffix(got, "_2") {
		t.Fatalf("long collision = (%q len=%d, %v)", got, len(got), suffixed)
	}
	// Reserved name like PATH gets suffixed automatically on derivation.
	got, suffixed = DeriveUniqueSecretVariableName("path", nil)
	if !suffixed || got != "PATH_2" {
		t.Fatalf("reserved derivation = (%q, %v), want (PATH_2, true)", got, suffixed)
	}
	// Normal user label under GIT_ derives directly without looping or prefix collision.
	got, suffixed = DeriveUniqueSecretVariableName("Git password", nil)
	if suffixed || got != "GIT_PASSWORD" {
		t.Fatalf("Git password derivation = (%q, %v), want (GIT_PASSWORD, false)", got, suffixed)
	}
	// Hostile prefix-rejecting predicate terminates cleanly via SECRET_ fallback.
	got, suffixed = DeriveUniqueSecretVariableName("Git password", func(s string) bool {
		return strings.HasPrefix(s, "GIT_")
	})
	if !suffixed || got != "SECRET_GIT_PASSWORD" {
		t.Fatalf("prefix-rejected derivation = (%q, %v), want (SECRET_GIT_PASSWORD, true)", got, suffixed)
	}
}

func TestValidateSecretVariable(t *testing.T) {
	if _, _, ok := ValidateSecretVariable("GRAFANA_PASS"); !ok {
		t.Fatal("expected GRAFANA_PASS to be valid")
	}
	if _, holder, ok := ValidateSecretVariable("PATH"); ok || holder != "environment" {
		t.Fatalf("PATH: ok=%v holder=%q, want false/environment", ok, holder)
	}
	if _, holder, ok := ValidateSecretVariable("IFS"); ok || holder != "shell" {
		t.Fatalf("IFS: ok=%v holder=%q, want false/shell", ok, holder)
	}
	for _, bad := range []string{"", "2fa", "my-token", "$GRAFANA_PASS", strings.Repeat("A", 65)} {
		if _, _, ok := ValidateSecretVariable(bad); ok {
			t.Errorf("expected %q to be invalid", bad)
		}
	}
}
