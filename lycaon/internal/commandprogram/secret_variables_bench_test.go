package commandprogram

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestSeedSecretsPreservesBaseEnvironment(t *testing.T) {
	ctx := context.Background()
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20})
	if err != nil {
		t.Fatalf("NewProgramMemory: %v", err)
	}
	vars, err := NewVariables(ctx, mem, "test", []string{"PATH=/usr/bin", "CUSTOM_HOST_ENV=keep-me"}, nil)
	if err != nil {
		t.Fatalf("NewVariables: %v", err)
	}
	defer vars.Close()

	err = vars.SeedSecrets(ctx, map[string]string{
		"CUSTOM_HOST_ENV": "pwsec_should_not_overwrite",
		"GRAFANA_PASS":    "pwsec_secret_ref_1",
	})
	if err != nil {
		t.Fatalf("SeedSecrets: %v", err)
	}

	if got, set := vars.Variable("CUSTOM_HOST_ENV"); !set || got != "keep-me" {
		t.Fatalf("CUSTOM_HOST_ENV = (%q, %v), want (keep-me, true)", got, set)
	}
	if got, set := vars.Variable("GRAFANA_PASS"); !set || got != "pwsec_secret_ref_1" {
		t.Fatalf("GRAFANA_PASS = (%q, %v), want (pwsec_secret_ref_1, true)", got, set)
	}
}

func BenchmarkSecretFreeCommandWith64Secrets(b *testing.B) {
	ctx := context.Background()
	bindings := make(map[string]string, 64)
	for i := 0; i < 64; i++ {
		bindings[fmt.Sprintf("SECRET_VAR_%02d", i)] = fmt.Sprintf("pwsec_%032d", i)
	}
	env := []string{"PATH=/usr/bin", "HOME=/tmp"}

	b.Run("0_secrets", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20})
			if err != nil {
				b.Fatal(err)
			}
			vars, err := NewVariables(ctx, mem, "bench", env, nil)
			if err != nil {
				b.Fatal(err)
			}
			vars.Close()
		}
	})

	b.Run("64_secrets", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20})
			if err != nil {
				b.Fatal(err)
			}
			vars, err := NewVariables(ctx, mem, "bench", env, nil)
			if err != nil {
				b.Fatal(err)
			}
			if err := vars.SeedSecrets(ctx, bindings); err != nil {
				b.Fatal(err)
			}
			vars.Close()
		}
	})
}
