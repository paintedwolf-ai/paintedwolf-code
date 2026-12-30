package stepbriefing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/sourceledger"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const profileVersion = "1"

// Ledger reads the durable records a step explanation uses.
type Ledger interface {
	EffectsByID(ctx context.Context, projectID string, ids []string) ([]sourceledger.Effect, error)
	EffectsInGroup(ctx context.Context, projectID, commandWindowID, gitTransitionID string) ([]sourceledger.Effect, error)
	CommandWindows(ctx context.Context, ids []string) (map[string]sourceledger.CommandWindow, error)
	GitTransitionsByIDs(ctx context.Context, ids []string) (map[string]sourceledger.GitTransition, error)
	CompareEffect(ctx context.Context, projectID, effectID string) (sourceledger.Comparison, error)
}

type Profile struct {
	ledger Ledger
	cause  briefing.CausalReader
}

var _ briefing.Profile = (*Profile)(nil)

func New(ledger Ledger, cause briefing.CausalReader) *Profile {
	return &Profile{ledger: ledger, cause: cause}
}

func (*Profile) ID() string              { return ProfileID }
func (*Profile) Version() string         { return profileVersion }
func (*Profile) Policy() briefing.Policy { return briefing.QueuedPolicy }

func decodeTarget(raw json.RawMessage) (wire.SourceStepBriefingTarget, error) {
	var target wire.SourceStepBriefingTarget
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&target); err != nil {
		return target, fmt.Errorf("%w: %w", briefing.ErrInvalidTarget, err)
	}
	if strings.TrimSpace(target.TargetKey) == "" {
		return target, fmt.Errorf("%w: target_key is required", briefing.ErrInvalidTarget)
	}
	switch briefing.TargetKind(target.Kind) {
	case briefing.TargetEffect, briefing.TargetCommand, briefing.TargetGit:
	case briefing.TargetOutside:
		if len(target.EffectIds) < 2 {
			return target, fmt.Errorf("%w: an outside group names at least two effects", briefing.ErrInvalidTarget)
		}
		if len(target.EffectIds) > maxOutsideMembers {
			return target, fmt.Errorf("%w: at most %d effects", briefing.ErrTargetUnavailable, maxOutsideMembers)
		}
	default:
		return target, fmt.Errorf("%w: unknown kind %q", briefing.ErrInvalidTarget, target.Kind)
	}
	return target, nil
}

// step is a resolved target: its effects and the call that made them.
type step struct {
	target  wire.SourceStepBriefingTarget
	effects []sourceledger.Effect
	// window is the command window of a command step.
	window *sourceledger.CommandWindow
	// git is the movement of a Git step.
	git *sourceledger.GitTransition
	// session and call name the action behind the step, when one exists.
	session, call string
}

// Resolve reads the step from the ledger by its own identity and checks the
// client's descriptor against it; the descriptor is never trusted.
func (p *Profile) Resolve(ctx context.Context, target briefing.Target) (briefing.Request, error) {
	wanted, err := decodeTarget(target.Ref)
	if err != nil {
		return briefing.Request{}, err
	}
	resolved, err := p.read(ctx, target.ProjectID, wanted)
	if err != nil {
		return briefing.Request{}, err
	}
	got := resolved.fingerprint()
	expectedScope := resolved.scope()
	// An effect never changes, so a target naming only its id is complete.
	if briefing.TargetKind(wanted.Kind) == briefing.TargetEffect && wanted.ScopeFingerprint == "" {
		wanted.ScopeFingerprint = got
		wanted.Scope = expectedScope
	}
	if got != wanted.ScopeFingerprint {
		return briefing.Request{}, fmt.Errorf("%w: the step changed since it was listed", briefing.ErrTargetUnavailable)
	}
	if !scopesEqual(wanted.Scope, expectedScope) {
		return briefing.Request{}, fmt.Errorf("%w: scope does not match the resolved step", briefing.ErrInvalidTarget)
	}
	sections, err := p.sections(ctx, target.ProjectID, resolved)
	if err != nil {
		return briefing.Request{}, err
	}
	canonical, err := json.Marshal(wanted)
	if err != nil {
		return briefing.Request{}, err
	}
	return briefing.Request{
		ProjectID: target.ProjectID, ProjectDir: target.ProjectDir, ProfileID: ProfileID, Version: profileVersion,
		TargetKey: wanted.TargetKey, TargetKind: briefing.TargetKind(wanted.Kind), TargetJSON: string(canonical), ScopeFingerprint: wanted.ScopeFingerprint,
		Manual: target.Manual, Policy: p.Policy(), Sections: sections, Action: resolved.action(),
	}, nil
}

func (p *Profile) read(ctx context.Context, projectID string, target wire.SourceStepBriefingTarget) (step, error) {
	out := step{target: target}
	var err error
	switch briefing.TargetKind(target.Kind) {
	case briefing.TargetEffect:
		out.effects, err = p.ledger.EffectsByID(ctx, projectID, []string{target.TargetKey})
	case briefing.TargetOutside:
		out.effects, err = p.ledger.EffectsByID(ctx, projectID, target.EffectIds)
	case briefing.TargetCommand:
		id := strings.TrimPrefix(target.TargetKey, "command:")
		windows, readErr := p.ledger.CommandWindows(ctx, []string{id})
		if readErr != nil {
			return out, readErr
		}
		window, ok := windows[id]
		if !ok || window.ProjectID != projectID {
			return out, fmt.Errorf("%w: unknown command window", briefing.ErrTargetUnavailable)
		}
		if window.State == wire.SourceCommandWindowRunning {
			return out, fmt.Errorf("%w: the command is still running", briefing.ErrTargetUnavailable)
		}
		out.window, out.session, out.call = &window, window.SessionID, window.ToolCallID
		out.effects, err = p.ledger.EffectsInGroup(ctx, projectID, id, "")
		if err == nil {
			out.effects, err = p.excludeGitOwned(ctx, projectID, out.effects)
		}
	case briefing.TargetGit:
		id := strings.TrimPrefix(target.TargetKey, "git:")
		changes, readErr := p.ledger.GitTransitionsByIDs(ctx, []string{id})
		if readErr != nil {
			return out, readErr
		}
		change, ok := changes[id]
		if !ok || change.ProjectID != projectID {
			return out, fmt.Errorf("%w: unknown Git movement", briefing.ErrTargetUnavailable)
		}
		out.git, out.session, out.call = &change, change.SessionID, change.ToolCallID
		out.effects, err = p.ledger.EffectsInGroup(ctx, projectID, "", id)
	case briefing.TargetActivity, briefing.TargetWorker:
		return out, fmt.Errorf("%w: unsupported step target %s", briefing.ErrInvalidTarget, target.Kind)
	}
	if errors.Is(err, sourceledger.ErrGroupTooLarge) {
		return out, fmt.Errorf("%w: %w", briefing.ErrTargetUnavailable, err)
	}
	if err != nil {
		return out, err
	}
	if kind := briefing.TargetKind(target.Kind); kind == briefing.TargetEffect || kind == briefing.TargetOutside {
		if len(out.effects) != max(1, len(target.EffectIds)) {
			return out, fmt.Errorf("%w: unknown effect", briefing.ErrTargetUnavailable)
		}
		if briefing.TargetKind(target.Kind) == briefing.TargetEffect {
			out.session, out.call = out.effects[0].SessionID, out.effects[0].ToolCallID
		}
	}
	return out, nil
}

func (s step) action() *briefing.ActionRef {
	if s.session == "" || s.call == "" {
		return nil
	}
	return &briefing.ActionRef{SessionID: s.session, ToolCallID: s.call}
}

// fingerprint recomputes the frozen scope the rail listed.
func (s step) fingerprint() string {
	switch briefing.TargetKind(s.target.Kind) {
	case briefing.TargetEffect:
		return fingerprint(s.effects[0].ID, s.effects[0].AfterVersionID)
	default:
		ids := make([]string, len(s.effects))
		for i, effect := range s.effects {
			ids[i] = effect.ID
		}
		return fingerprint(append([]string{s.target.TargetKey}, ids...)...)
	}
}

func (s step) scope() wire.SourceStepBriefingScope {
	kind := briefing.TargetKind(s.target.Kind)
	switch kind {
	case briefing.TargetEffect:
		return wire.SourceStepBriefingScope{
			Kind:    wire.SourceStepBriefingScopeKindFile,
			RootIds: []string{s.effects[0].RootID},
			FileID:  s.effects[0].FileID,
		}
	case briefing.TargetGit:
		rootIDs := make([]string, 0, len(s.effects)+1)
		if s.git != nil {
			rootIDs = append(rootIDs, s.git.RootID)
		}
		for _, effect := range s.effects {
			rootIDs = append(rootIDs, effect.RootID)
		}
		return wire.SourceStepBriefingScope{
			Kind:    wire.SourceStepBriefingScopeKindGit,
			RootIds: unique(rootIDs),
		}
	default:
		rootIDs := make([]string, 0, len(s.effects))
		for _, effect := range s.effects {
			rootIDs = append(rootIDs, effect.RootID)
		}
		return wire.SourceStepBriefingScope{
			Kind:    wire.SourceStepBriefingScopeKind(kind),
			RootIds: unique(rootIDs),
		}
	}
}

func scopesEqual(got, want wire.SourceStepBriefingScope) bool {
	return got.Kind == want.Kind &&
		got.BranchID == want.BranchID &&
		got.FileID == want.FileID &&
		slices.Equal(got.RootIds, want.RootIds)
}

// excludeGitOwned applies the same Git-before-command ownership rule as Targets
// so effects attributed to a Git movement are not double-counted in a command step.
func (p *Profile) excludeGitOwned(ctx context.Context, projectID string, effects []sourceledger.Effect) ([]sourceledger.Effect, error) {
	var gitIDs []string
	for _, effect := range effects {
		if id := strings.TrimSpace(effect.GitTransitionID); id != "" && !slices.Contains(gitIDs, id) {
			gitIDs = append(gitIDs, id)
		}
	}
	if len(gitIDs) == 0 {
		return effects, nil
	}
	changes, err := p.ledger.GitTransitionsByIDs(ctx, gitIDs)
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return effects, nil
	}
	kept := make([]sourceledger.Effect, 0, len(effects))
	for _, effect := range effects {
		if id := strings.TrimSpace(effect.GitTransitionID); id != "" {
			if change, ok := changes[id]; ok && change.ProjectID == projectID {
				continue
			}
		}
		kept = append(kept, effect)
	}
	return kept, nil
}

// ledgerParts reads through the ledger's walk, command, Git and comparison
// stores.
type ledgerParts struct {
	*sourceledger.Walk
	*sourceledger.Commands
	*sourceledger.Git
	*sourceledger.Comparisons
}

// LedgerOf is the profile's view of a source ledger.
func LedgerOf(store *sourceledger.Store) Ledger {
	return ledgerParts{Walk: store.Walk, Commands: store.Commands, Git: store.Git, Comparisons: store.Comparisons}
}
