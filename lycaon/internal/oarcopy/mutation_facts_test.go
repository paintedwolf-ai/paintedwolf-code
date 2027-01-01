package oarcopy

import (
	"slices"
	"testing"
)

func TestSyntaxRecoveryTracksTheCommandCatalog(t *testing.T) {
	if got := syntaxOverrideCommands("command"); !slices.Contains(got, "tee") {
		t.Fatalf("missing executable remedy: %v", got)
	}
	if got := syntaxOverrideCommands("write"); len(got) != 0 {
		t.Fatalf("structured invocation got command guidance: %v", got)
	}
}
