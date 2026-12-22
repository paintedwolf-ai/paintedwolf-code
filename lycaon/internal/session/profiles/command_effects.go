package profiles

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type effectiveModeResolver interface {
	ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error)
}

var readOnlyCommandEffects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)

// ForSession returns the effective tool profiles constrained by the session posture.
func (m *Service) ForSession(ctx context.Context, sess *api.Session) []sandbox.ToolProfile {
	var profiles []sandbox.ToolProfile
	if m != nil && m.catalog != nil {
		if view := m.catalog.ViewForSession(ctx, sess); view != nil {
			if view.Unavailable != nil {
				return nil
			}
			profiles = view.ToolProfiles
		}
	}
	if len(profiles) == 0 {
		profiles, _ = sandbox.LoadToolProfiles()
	}
	if sess == nil {
		return profiles
	}
	return m.ConstrainCommandProfiles(ctx, sess.ID, profiles)
}

// ConstrainCommandProfiles freezes the actual session posture and round mode
// restriction into the same effective profiles that the sandbox snapshots for
// native admission. Lookup failure closes only the command surface; retained
// interfaces still follow their existing owner and workflow policies.
func (m *Service) ConstrainCommandProfiles(ctx context.Context, sessionID string, input []sandbox.ToolProfile) []sandbox.ToolProfile {
	var sess *api.Session
	if m != nil && m.store != nil {
		sess, _ = m.store.Get(ctx, sessionID)
	}
	return m.ConstrainSessionProfiles(ctx, sess, input)
}

// ConstrainSessionProfiles applies sess's posture restriction to input; a nil
// session or an unresolved posture closes the command surface.
func (m *Service) ConstrainSessionProfiles(ctx context.Context, sess *api.Session, input []sandbox.ToolProfile) []sandbox.ToolProfile {
	var allowed toolcontract.CommandEffects
	if m != nil && sess != nil {
		if registry, err := m.EffectivePostures(ctx, sess); err == nil {
			if posture, err := registry.Get(sess.Posture); err == nil {
				if mode, ok := m.effectiveCommandMode(ctx, sess.ID); ok {
					allowed = posture.CommandEffects
					if mode == api.SessionModeAsk {
						allowed &= readOnlyCommandEffects
					}
				}
			}
		}
	}
	output := slices.Clone(input)
	if m != nil && sess != nil && m.workspace != nil && m.workspace.Applies(ctx, projectcontrib.SurfaceProjectSettings, sess) {
		if dirs := m.workspace.SettingsRoots(ctx, sess); len(dirs) > 0 {
			narrowed, err := ApplyProjectRecordsOverlays(output, dirs)
			if err != nil {
				// Fail closed on invalid, widening, or unmapped project records overlays.
				for index := range output {
					output[index].RecordWrites = []recordrelations.Kind{}
				}
			} else {
				output = narrowed
			}
		}
	}
	for index := range output {
		output[index].CommandEffects &= allowed
	}
	return output
}

func (m *Service) effectiveCommandMode(ctx context.Context, sessionID string) (api.SessionMode, bool) {
	if mode, ok := hostctx.RoundMode(ctx, sessionID); ok {
		return mode, mode == api.SessionModeAgent || mode == api.SessionModeAsk
	}
	if m == nil || m.store == nil {
		return "", false
	}
	resolver, ok := m.store.(effectiveModeResolver)
	if !ok {
		return "", false
	}
	root, err := resolver.ResolveEffectiveMode(ctx, sessionID)
	if err != nil {
		return "", false
	}
	mode, err := root.WithModeIntent(nil)
	return mode, err == nil
}
