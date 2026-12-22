package oarcopy

import (
	"slices"
	"testing"
)

func TestSyntaxRecoveryTracksTheCommandCatalog(t *testing.T) {
	got := syntaxOverrideCommands("command")
	if !slices.Contains(got, "tee") {
		t.Fatalf("missing executable remedy tee: %v", got)
	}
	for _, retired := range []string{"edit", "replace-lines", "code-rewrite"} {
		if slices.Contains(got, retired) {
			t.Fatalf("retired form %s still listed in syntax remedies: %v", retired, got)
		}
	}
	if got := syntaxOverrideCommands("write"); len(got) != 0 {
		t.Fatalf("structured invocation got command guidance: %v", got)
	}
}
