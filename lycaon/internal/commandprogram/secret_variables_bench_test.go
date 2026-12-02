package commandprogram

import (
	"context"
	"fmt"
	"sync/atomic"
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

func TestLazySecretBindingsZeroReadsOnSecretFreeProgram(t *testing.T) {
	ctx := context.Background()
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 64 << 20})
	if err != nil {
		t.Fatalf("NewProgramMemory: %v", err)
	}
	var storeReads atomic.Int64
	vars, err := NewVariables(ctx, mem, "test", []string{"PATH=/usr/bin"}, nil)
	if err != nil {
		t.Fatalf("NewVariables: %v", err)
	}
	defer vars.Close()
	vars.SetSecretBindingLoader(func() (map[string]string, error) {
		storeReads.Add(1)
		return map[string]string{"GRAFANA_PASS": "pwsec_secret_ref_1"}, nil
	})

	// Ordinary local variable assignment + read triggers 0 store reads.
	if err := vars.Assign(ctx, "X", "hello"); err != nil {
		t.Fatalf("Assign X: %v", err)
	}
	if got, set := vars.Variable("X"); !set || got != "hello" {
		t.Fatalf("X = (%q, %v), want (hello, true)", got, set)
	}
	if got, set := vars.Variable("PATH"); !set || got != "/usr/bin" {
		t.Fatalf("PATH = (%q, %v), want (/usr/bin, true)", got, set)
	}
	if storeReads.Load() != 0 {
		t.Fatalf("expected 0 store reads for local/base-env variables, got %d", storeReads.Load())
	}

	// First lookup of an unassigned variable triggers exactly 1 store read.
	if got, set := vars.Variable("GRAFANA_PASS"); !set || got != "pwsec_secret_ref_1" {
		t.Fatalf("GRAFANA_PASS = (%q, %v), want (pwsec_secret_ref_1, true)", got, set)
	}
	if storeReads.Load() != 1 {
		t.Fatalf("expected 1 store read after secret lookup, got %d", storeReads.Load())
	}

	// Subsequent lookups and unsets reuse the single snapshot.
	vars.Unset("GRAFANA_PASS")
	if got, set := vars.Variable("GRAFANA_PASS"); set || got != "" {
		t.Fatalf("unset GRAFANA_PASS = (%q, %v), want ('', false)", got, set)
	}
	if storeReads.Load() != 1 {
		t.Fatalf("expected still 1 store read after unset, got %d", storeReads.Load())
	}
}

func BenchmarkSecretFreeCommandWith64Secrets(b *testing.B) {
	ctx := context.Background()
	bindings := make(map[string]string, 64)
	for i := 0; i < 64; i++ {
		bindings[fmt.Sprintf("SECRET_VAR_%02d", i)] = fmt.Sprintf("pwsec_%032d", i)
	}
	env := []string{"PATH=/usr/bin", "HOME=/tmp"}

	b.Run("empty_project_local_var", func(b *testing.B) {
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
			_ = vars.Assign(ctx, "X", "literal")
			_, _ = vars.Variable("X")
			vars.Close()
		}
	})

	b.Run("populated_64_secrets_lazy_local_var", func(b *testing.B) {
		var reads atomic.Int64
		loader := func() (map[string]string, error) {
			reads.Add(1)
			return bindings, nil
		}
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
			vars.SetSecretBindingLoader(loader)
			_ = vars.Assign(ctx, "X", "literal")
			_, _ = vars.Variable("X")
			vars.Close()
		}
		b.ReportMetric(float64(reads.Load())/float64(b.N), "store_reads/op")
	})
}
