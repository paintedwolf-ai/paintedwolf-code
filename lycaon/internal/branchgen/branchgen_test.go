package branchgen

import (
	"path/filepath"
	"testing"
)

func TestRegistryAdvanceAndNonceIsolation(t *testing.T) {
	t.Parallel()
	r1 := New()
	r2 := New()

	root := filepath.Join(t.TempDir(), "branch-a")
	tok1 := r1.Token(root)
	if tok1 == "" {
		t.Fatal("expected non-empty token")
	}
	if again := r1.Token(root); again != tok1 {
		t.Fatalf("token drifted without advance: %q != %q", again, tok1)
	}
	if otherRestart := r2.Token(root); otherRestart == tok1 {
		t.Fatalf("distinct engine nonce produced identical token %q", tok1)
	}

	tok2 := r1.Advance(root)
	if tok2 == tok1 {
		t.Fatalf("Advance did not change token: %q", tok2)
	}
	if got := r1.Token(root); got != tok2 {
		t.Fatalf("Token after Advance = %q want %q", got, tok2)
	}

	// Lane generation change produces a distinct token even at the same root.
	gen1 := r1.TokenForLane(root, 1)
	gen2 := r1.TokenForLane(root, 2)
	if gen1 == gen2 || gen1 == tok2 {
		t.Fatalf("lane generation tokens collided: base=%q g1=%q g2=%q", tok2, gen1, gen2)
	}
}

func TestDistinctRootsWithEqualCountersProduceDistinctTokens(t *testing.T) {
	t.Parallel()
	reg := New()
	base := t.TempDir()
	rootA := filepath.Join(base, "worker.1")
	rootB := filepath.Join(base, "worker.2")

	// Both roots advance once (both per-root counters read 1).
	tokA := reg.Advance(rootA)
	tokB := reg.Advance(rootB)
	if tokA == tokB {
		t.Fatalf("distinct roots with equal counter 1 produced identical token %q", tokA)
	}
	if gotA, gotB := reg.Token(rootA), reg.Token(rootB); gotA != tokA || gotB != tokB || gotA == gotB {
		t.Fatalf("tokens mismatch: A=%q (want %q), B=%q (want %q)", gotA, tokA, gotB, tokB)
	}
}
