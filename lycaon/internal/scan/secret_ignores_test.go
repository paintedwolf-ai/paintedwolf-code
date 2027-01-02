package scan

import (
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"testing"

	"github.com/lycaon/lycaon/internal/projectignore"
	scanignore "github.com/lycaon/lycaon/internal/scan/ignores"

	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSecretExceptionRequiresEveryValueBehindFinding(t *testing.T) {
	finding := findingstest.Finding("fixture", api.FindingLevelHigh, "fixture", "fixture.env", 1)
	finding.Properties.Lycaon.Kind = api.FindingKindSecret
	result := &scanoutput.Result{Findings: []api.SecurityFinding{finding, finding}, SecretIdentities: []scanoutput.SecretIdentity{{FindingIndex: 0, ValueFingerprint: "accepted"}}}
	decisions := map[string]projectignore.SecretEntry{"accepted": {Value: "fixture", Reason: "example"}}
	active, ignored := partitionSecretIgnores(result, result.Findings, decisions)
	if len(active) != 2 || len(ignored) != 0 {
		t.Fatal("unknown value inherited colliding finding identity")
	}
	result.SecretIdentities = append(result.SecretIdentities, scanoutput.SecretIdentity{FindingIndex: 1, ValueFingerprint: "different"})
	active, ignored = partitionSecretIgnores(result, result.Findings, decisions)
	if len(active) != 2 || len(ignored) != 0 {
		t.Fatal("unaccepted value inherited colliding finding identity")
	}
	decisions["different"] = projectignore.SecretEntry{Value: "another fixture", Reason: "example"}
	active, ignored = partitionSecretIgnores(result, result.Findings, decisions)
	if len(active) != 0 || len(ignored) != 2 || len(result.Findings) != 2 {
		t.Fatal("classification lost raw findings or required a duplicate finding rule")
	}
}

func TestIgnoreEntryKeyPreservesSpacesInPathIdentity(t *testing.T) {
	trimmed := scanignore.IgnoreRule{
		Source:      scanignore.IgnoreSourceProject,
		IgnoreEntry: scanignore.IgnoreEntry{Path: "src/notes", Reason: "trimmed"},
	}
	spaced := scanignore.IgnoreRule{
		Source:      scanignore.IgnoreSourceProject,
		IgnoreEntry: scanignore.IgnoreEntry{Path: "src/notes ", Reason: "spaced"},
	}
	if got := IgnoreEntryKey(spaced); got != "project:path: src/notes " {
		t.Fatalf("IgnoreEntryKey(spaced) = %q, want %q", got, "project:path: src/notes ")
	}
	if IgnoreEntryKey(spaced) == IgnoreEntryKey(trimmed) {
		t.Fatalf("IgnoreEntryKey collapsed %q and %q to %q", spaced.Path, trimmed.Path, IgnoreEntryKey(spaced))
	}
	idRule := scanignore.IgnoreRule{
		Source:      scanignore.IgnoreSourceProject,
		IgnoreEntry: scanignore.IgnoreEntry{ID: "entry ", Path: "src/a", Reason: "with id"},
	}
	if got := IgnoreEntryKey(idRule); got != "entry " {
		t.Fatalf("IgnoreEntryKey(idRule) = %q, want %q", got, "entry ")
	}
}
