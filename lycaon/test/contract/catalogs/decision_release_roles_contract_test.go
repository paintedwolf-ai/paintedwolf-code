package contract

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type decisionReleaseRolesContract struct {
	Version       int           `json:"version"`
	RequiredHeads []decide.Head `json:"required_heads"`
	OptionalHeads []decide.Head `json:"optional_heads"`
	PreloadHead   decide.Head   `json:"preload_head"`
	TurnKinds     []string      `json:"turn_kinds"`
	VetoKind      string        `json:"veto_kind"`
}

// TestDecisionReleaseRolesContractParity verifies that schemas/decision-release-roles.json
// matches the typed Go decision head and turn-kind constants as well as the shipped
// decisions.yaml and decision-release.json catalogs.
func TestDecisionReleaseRolesContractParity(t *testing.T) {
	repo := contractcheck.RepoRoot(t)
	raw := contractcheck.ReadRepoFile(t, repo, "schemas/decision-release-roles.json")

	var roles decisionReleaseRolesContract
	if err := json.Unmarshal([]byte(raw), &roles); err != nil {
		t.Fatalf("parse schemas/decision-release-roles.json: %v", err)
	}
	if roles.Version != 1 {
		t.Fatalf("version = %d, want 1", roles.Version)
	}

	knownHeads := decide.Heads()
	wantRequired := []decide.Head{decide.HeadTurnLoad, decide.HeadUnitRank, decide.HeadCodeRank}
	wantOptional := []decide.Head{decide.HeadWebRank}

	if !slices.Equal(roles.RequiredHeads, wantRequired) {
		t.Fatalf("required_heads = %v, want %v", roles.RequiredHeads, wantRequired)
	}
	if !slices.Equal(roles.OptionalHeads, wantOptional) {
		t.Fatalf("optional_heads = %v, want %v", roles.OptionalHeads, wantOptional)
	}
	for _, head := range append(slices.Clone(roles.RequiredHeads), roles.OptionalHeads...) {
		if !slices.Contains(knownHeads, head) {
			t.Fatalf("contract head %q is not in decide.Heads() (%v)", head, knownHeads)
		}
	}
	if roles.PreloadHead != decide.HeadTurnLoad {
		t.Fatalf("preload_head = %q, want %q", roles.PreloadHead, decide.HeadTurnLoad)
	}
	if roles.VetoKind != turnload.KindAnswerOnly {
		t.Fatalf("veto_kind = %q, want %q", roles.VetoKind, turnload.KindAnswerOnly)
	}

	spec, err := turnload.LoadCatalog()
	if err != nil {
		t.Fatalf("turnload.LoadCatalog: %v", err)
	}
	if _, ok := spec.Turn.Kind.Options[roles.VetoKind]; !ok {
		t.Fatalf("decisions.yaml turn.kind.options does not declare veto_kind %q", roles.VetoKind)
	}
	gotKinds := slices.Sorted(slices.Values(roles.TurnKinds))
	wantKinds := slices.Sorted(maps.Keys(spec.Turn.Kind.Options))
	if !slices.Equal(gotKinds, wantKinds) {
		t.Fatalf("turn_kinds = %v, want decisions.yaml turn.kind.options keys %v", gotKinds, wantKinds)
	}

	releaseRaw, err := config.Read(config.DecisionRelease)
	if err != nil {
		t.Fatalf("read %s: %v", config.DecisionRelease, err)
	}
	var release struct {
		Heads map[decide.Head]json.RawMessage `json:"heads"`
	}
	if err := json.Unmarshal(releaseRaw, &release); err != nil {
		t.Fatalf("parse %s: %v", config.DecisionRelease, err)
	}
	allowed := append(slices.Clone(roles.RequiredHeads), roles.OptionalHeads...)
	for _, req := range roles.RequiredHeads {
		if _, ok := release.Heads[req]; !ok {
			t.Fatalf("%s missing required head %q", config.DecisionRelease, req)
		}
	}
	for head := range release.Heads {
		if !slices.Contains(allowed, head) {
			t.Fatalf("%s pins head %q outside contract allowed heads %v", config.DecisionRelease, head, allowed)
		}
	}
}
