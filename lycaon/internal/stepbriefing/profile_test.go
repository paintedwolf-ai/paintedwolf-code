package stepbriefing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type fakeLedger struct {
	effects map[string]sourceledger.Effect
	windows map[string]sourceledger.CommandWindow
	gits    map[string]sourceledger.GitTransition
	groups  map[string][]sourceledger.Effect
}

func (l fakeLedger) EffectsByID(_ context.Context, _ string, ids []string) ([]sourceledger.Effect, error) {
	var out []sourceledger.Effect
	for _, id := range ids {
		if effect, ok := l.effects[id]; ok {
			out = append(out, effect)
		}
	}
	return out, nil
}

func (l fakeLedger) EffectsInGroup(_ context.Context, _, window, git string) ([]sourceledger.Effect, error) {
	return l.groups[window+git], nil
}

func (l fakeLedger) CommandWindows(_ context.Context, ids []string) (map[string]sourceledger.CommandWindow, error) {
	return l.windows, nil
}

func (l fakeLedger) GitTransitionsByIDs(_ context.Context, ids []string) (map[string]sourceledger.GitTransition, error) {
	if len(l.gits) == 0 {
		return nil, nil
	}
	out := make(map[string]sourceledger.GitTransition, len(ids))
	for _, id := range ids {
		if g, ok := l.gits[id]; ok {
			out[id] = g
		}
	}
	return out, nil
}

func (l fakeLedger) CompareEffect(_ context.Context, _, id string) (sourceledger.Comparison, error) {
	return sourceledger.Comparison{EffectID: id,
		Before: sourceledger.ComparisonSide{Path: "a.go", Availability: wire.SourceContentAvailabilityAvailable, Content: "package a\n"},
		After:  sourceledger.ComparisonSide{Path: "a.go", Availability: wire.SourceContentAvailabilityAvailable, Content: "package a\n\nfunc Refresh() {}\n"}}, nil
}

type fakeCause struct{}

func (fakeCause) ReadActionCause(context.Context, briefing.ActionRef) (briefing.CausalRead, error) {
	return briefing.CausalRead{Found: true, Intent: "Add token refresh", IntentID: "u1", Call: briefing.CallExcerpt{Name: "edit", Args: `{"path":"a.go"}`}}, nil
}

func agentEffect(id string) sourceledger.Effect {
	return sourceledger.Effect{ID: id, RootID: "r", FileID: "f-" + id, Path: "a.go", AfterVersionID: "v-" + id, SessionID: "s", ToolCallID: "call"}
}

func target(t wire.SourceStepBriefingTarget) briefing.Target {
	raw, _ := json.Marshal(t)
	return briefing.Target{ProjectID: "p", Ref: raw}
}

func TestEffectStepAsksPurposeAndChange(t *testing.T) {
	ledger := fakeLedger{effects: map[string]sourceledger.Effect{"e1": agentEffect("e1")}}
	request, err := New(ledger, fakeCause{}).Resolve(t.Context(), target(wire.SourceStepBriefingTarget{Kind: "effect", TargetKey: "e1", ScopeFingerprint: fingerprint("e1", "v-e1"),
		Scope: wire.SourceStepBriefingScope{Kind: "file", RootIds: []string{"r"}, FileID: "f-e1"}}))
	testutil.FailErr(t, "resolve", err)
	ids := []string{}
	for _, section := range request.Sections {
		ids = append(ids, section.ID)
	}
	if len(ids) != 3 || ids[0] != "purpose" || ids[1] != "change" || ids[2] != "outcome" {
		t.Fatalf("sections %v", ids)
	}
	change := request.Sections[1]
	if len(change.Manifest.Items) == 0 || change.Manifest.Items[0].Key != "diffs" || change.Manifest.Items[0].Inclusion != briefing.IncludedWhole {
		t.Fatalf("change manifest items = %+v", change.Manifest.Items)
	}
	diffText := change.Manifest.Items[0].Text
	if strings.Contains(diffText, "content unavailable") {
		t.Fatalf("change section fell back to unavailable diff: %q", diffText)
	}
	if !strings.Contains(diffText, "+ func Refresh() {}") || strings.Contains(diffText, "- func Refresh() {}") {
		t.Fatalf("change diff missing expected addition direction:\n%s", diffText)
	}
	if !strings.Contains(change.Prompt.User, "+ func Refresh() {}") || strings.Contains(change.Prompt.User, "- func Refresh() {}") {
		t.Fatalf("change prompt missing expected addition direction:\n%s", change.Prompt.User)
	}
	if request.Sections[2].Text != "Changed 1 file" {
		t.Fatalf("outcome %q", request.Sections[2].Text)
	}
}

func TestOutsideGroupHasNoPurpose(t *testing.T) {
	ledger := fakeLedger{effects: map[string]sourceledger.Effect{"o1": {ID: "o1", FileID: "f1"}, "o2": {ID: "o2", FileID: "f2"}}}
	request, err := New(ledger, fakeCause{}).Resolve(t.Context(), target(wire.SourceStepBriefingTarget{Kind: "outside", TargetKey: "outside:o1",
		EffectIds: []string{"o1", "o2"}, ScopeFingerprint: fingerprint("outside:o1", "o1", "o2"), Scope: wire.SourceStepBriefingScope{Kind: "outside"}}))
	testutil.FailErr(t, "resolve", err)
	if request.Sections[0].ID == "purpose" {
		t.Fatal("an outside group with no session asked why it was made")
	}
}

func TestStepRefusals(t *testing.T) {
	ledger := fakeLedger{
		effects: map[string]sourceledger.Effect{"e1": agentEffect("e1")},
		windows: map[string]sourceledger.CommandWindow{"w": {ID: "w", ProjectID: "p", State: wire.SourceCommandWindowRunning}},
		groups:  map[string][]sourceledger.Effect{"w": {{ID: "e-w", RootID: "r", FileID: "f-w", Path: "a.go", AfterVersionID: "v-w", CommandWindowID: "w"}}},
	}
	profile := New(ledger, fakeCause{})
	command := wire.SourceStepBriefingTarget{Kind: "command", TargetKey: "command:w", ScopeFingerprint: fingerprint("command:w", "e-w"),
		Scope: wire.SourceStepBriefingScope{Kind: wire.SourceStepBriefingScopeKindCommand, RootIds: []string{"r"}}}
	cases := map[string]struct {
		target wire.SourceStepBriefingTarget
		want   error
	}{
		"unknown kind":    {wire.SourceStepBriefingTarget{Kind: "other", TargetKey: "k"}, briefing.ErrInvalidTarget},
		"outside of one":  {wire.SourceStepBriefingTarget{Kind: "outside", TargetKey: "k", EffectIds: []string{"a"}}, briefing.ErrInvalidTarget},
		"changed scope":   {wire.SourceStepBriefingTarget{Kind: "effect", TargetKey: "e1", ScopeFingerprint: "stale"}, briefing.ErrTargetUnavailable},
		"running command": {command, briefing.ErrTargetUnavailable},
		"unknown effect":  {wire.SourceStepBriefingTarget{Kind: "effect", TargetKey: "missing"}, briefing.ErrTargetUnavailable},
	}
	for name, c := range cases {
		if _, err := profile.Resolve(t.Context(), target(c.target)); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The same command step resolves as soon as the command has ended.
	ledger.windows["w"] = sourceledger.CommandWindow{ID: "w", ProjectID: "p", State: wire.SourceCommandWindowEnded}
	if _, err := profile.Resolve(t.Context(), target(command)); err != nil {
		t.Fatalf("ended command: %v", err)
	}
}

// The gutter names a change by its effect alone and lands on Walk's target.
func TestEffectNamedByIDMatchesTheWalkTarget(t *testing.T) {
	ledger := fakeLedger{effects: map[string]sourceledger.Effect{"e1": agentEffect("e1")}}
	profile := New(ledger, fakeCause{})
	fromGutter, err := profile.Resolve(t.Context(), target(wire.SourceStepBriefingTarget{Kind: "effect", TargetKey: "e1"}))
	testutil.FailErr(t, "resolve by id", err)
	fromWalk, err := profile.Resolve(t.Context(), target(wire.SourceStepBriefingTarget{Kind: "effect", TargetKey: "e1", ScopeFingerprint: fingerprint("e1", "v-e1"),
		Scope: wire.SourceStepBriefingScope{Kind: "file", RootIds: []string{"r"}, FileID: "f-e1"}}))
	testutil.FailErr(t, "resolve from walk", err)
	if fromGutter.TargetKey != fromWalk.TargetKey || fromGutter.ScopeFingerprint != fromWalk.ScopeFingerprint {
		t.Fatalf("gutter %s/%s, walk %s/%s", fromGutter.TargetKey, fromGutter.ScopeFingerprint, fromWalk.TargetKey, fromWalk.ScopeFingerprint)
	}
	for i := range fromGutter.Sections {
		a, _ := fromGutter.Sections[i].Manifest.Hash()
		b, _ := fromWalk.Sections[i].Manifest.Hash()
		if a != b {
			t.Fatalf("section %s hashes differ", fromGutter.Sections[i].ID)
		}
	}
}

func TestCommandStepExcludesGitOwnedEffectsAndValidatesScope(t *testing.T) {
	cmdOnly := sourceledger.Effect{ID: "e-cmd", RootID: "root", FileID: "f-cmd", Path: "a.go", AfterVersionID: "v-cmd", CommandWindowID: "c1"}
	gitOwned := sourceledger.Effect{ID: "e-git", RootID: "root", FileID: "f-git", Path: "b.go", AfterVersionID: "v-git", CommandWindowID: "c1", GitTransitionID: "g1"}
	ledger := fakeLedger{
		windows: map[string]sourceledger.CommandWindow{"c1": {ID: "c1", ProjectID: "p", State: wire.SourceCommandWindowEnded, SessionID: "s", ToolCallID: "call"}},
		gits:    map[string]sourceledger.GitTransition{"g1": {ID: "g1", ProjectID: "p", RootID: "root", SessionID: "s", ToolCallID: "call"}},
		groups: map[string][]sourceledger.Effect{
			"c1": {cmdOnly, gitOwned},
			"g1": {gitOwned},
		},
	}
	page := wire.SourceWalkResponse{
		GitChanges: []wire.SourceGitChange{{ID: "g1", Ordinal: 2, RootID: "root"}},
		Commands:   []wire.SourceCommandWindow{{ID: "c1", Ordinal: 1}},
		Files: []wire.SourceWalkFile{{Effects: []wire.SourceWalkEffect{
			effect("e-cmd", 1, func(e *wire.SourceWalkEffect) { e.CommandID = ptr("c1") }),
			effect("e-git", 2, func(e *wire.SourceWalkEffect) { e.CommandID = ptr("c1"); e.GitChangeID = ptr("g1") }),
		}}},
	}
	targets := Targets(page)
	cmdTarget := targets["command:c1"]
	profile := New(ledger, fakeCause{})

	req, err := profile.Resolve(t.Context(), target(cmdTarget))
	testutil.FailErr(t, "resolve command step excluding git-owned effect", err)
	last := req.Sections[len(req.Sections)-1]
	if last.ID != "outcome" || last.Text != "Changed 1 file" {
		t.Fatalf("command outcome = %+v, want Changed 1 file (git-owned effect must not be double-counted)", last)
	}

	badScope := cmdTarget
	badScope.Scope = wire.SourceStepBriefingScope{Kind: wire.SourceStepBriefingScopeKindFile, RootIds: []string{"other-root"}, FileID: "forged"}
	if _, err := profile.Resolve(t.Context(), target(badScope)); !errors.Is(err, briefing.ErrInvalidTarget) {
		t.Fatalf("forged scope resolve err = %v, want ErrInvalidTarget", err)
	}
}
