package main

import (
	"runtime/debug"
	"testing"
)

func TestApplyDefaultServeMemoryLimit(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		debug.SetMemoryLimit(orig)
	})

	t.Setenv("GOMEMLIMIT", "")
	prev, applied := applyDefaultServeMemoryLimit()
	if !applied {
		t.Fatal("expected default serve memory limit to be applied when GOMEMLIMIT is unset")
	}
	if prev != orig {
		t.Fatalf("previous limit = %d, want %d", prev, orig)
	}
	if got := debug.SetMemoryLimit(-1); got != defaultServeMemoryLimit {
		t.Fatalf("active memory limit = %d, want %d", got, defaultServeMemoryLimit)
	}
}

func TestApplyDefaultServeMemoryLimitRespectsExplicitEnv(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		debug.SetMemoryLimit(orig)
	})

	const custom int64 = 400 << 20
	debug.SetMemoryLimit(custom)
	t.Setenv("GOMEMLIMIT", "400MiB")

	_, applied := applyDefaultServeMemoryLimit()
	if applied {
		t.Fatal("expected explicit GOMEMLIMIT env var to prevent default override")
	}
	if got := debug.SetMemoryLimit(-1); got != custom {
		t.Fatalf("active memory limit = %d, want %d", got, custom)
	}
}
