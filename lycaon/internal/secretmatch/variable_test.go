package secretmatch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type secretVariableFixture struct {
	Cases []secretVariableFixtureCase `json:"cases"`
}

type secretVariableFixtureCase struct {
	Name           string                `json:"name"`
	Label          string                `json:"label"`
	Occupied       []string              `json:"occupied"`
	OccupiedRanges []secretOccupiedRange `json:"occupied_ranges"`
	Expected       string                `json:"expected"`
	Suffixed       bool                  `json:"suffixed"`
}

type secretOccupiedRange struct {
	Stem string `json:"stem"`
	From int    `json:"from"`
	To   int    `json:"to"`
}

func expandFixtureOccupied(tc secretVariableFixtureCase) map[string]bool {
	total := len(tc.Occupied)
	for _, r := range tc.OccupiedRanges {
		if r.To >= r.From {
			total += r.To - r.From + 1
		}
	}
	if total == 0 {
		return nil
	}
	used := make(map[string]bool, total)
	for _, name := range tc.Occupied {
		used[name] = true
	}
	for _, r := range tc.OccupiedRanges {
		for n := r.From; n <= r.To; n++ {
			suffix := fmt.Sprintf("_%d", n)
			stemLen := min(len(r.Stem), MaxSecretVariableLength-len(suffix))
			used[r.Stem[:stemLen]+suffix] = true
		}
	}
	return used
}

func TestDeriveUniqueSecretVariableNameSharedFixture(t *testing.T) {
	path := filepath.Join("..", "..", "..", "schemas", "fixtures", "secret-variable-names.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared secret variable fixture: %v", err)
	}
	var fixture secretVariableFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatalf("%s has no cases", path)
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			used := expandFixtureOccupied(tc)
			var occupied func(string) bool
			if used != nil {
				occupied = func(s string) bool { return used[s] }
			}
			got, suffixed := DeriveUniqueSecretVariableName(tc.Label, occupied)
			if got != tc.Expected || suffixed != tc.Suffixed {
				t.Fatalf("DeriveUniqueSecretVariableName(%q) = (%q, %v), want (%q, %v)",
					tc.Label, got, suffixed, tc.Expected, tc.Suffixed)
			}
		})
	}
}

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
