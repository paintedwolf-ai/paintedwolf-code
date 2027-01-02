package profiles

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type effectiveModeResolver interface {
	ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error)
}

var readOnlyCommandEffects, _ = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)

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

// ConstrainSessionProfiles applies to input what sess's folders, posture and
// mode leave of it; a nil session or an unresolved posture or mode closes the
// command surface. Without a folder, a command reaches records only.
func (m *Service) ConstrainSessionProfiles(ctx context.Context, sess *api.Session, input []sandbox.ToolProfile) []sandbox.ToolProfile {
	var allowed, posture toolcontract.CommandEffects
	askMode := false
	if m != nil && sess != nil {
		if registry, err := m.EffectivePostures(ctx, sess); err == nil {
			if spec, err := registry.Get(sess.Posture); err == nil {
				mode, modeErr := m.sessionCommandMode(ctx, sess)
				if modeErr != nil {
					slog.WarnContext(ctx, "command profile mode lookup failed; closing command surface", "session_id", sess.ID, "error", modeErr)
				} else {
					posture = spec.CommandEffects
					allowed = posture
					if mode == api.SessionModeAsk {
						askMode = true
						allowed &= readOnlyCommandEffects
					}
				}
			}
		}
	}
	output := sandbox.ProfilesFor(input, m.hasFolder(ctx, sess))
	for index := range output {
		granted := output[index].CommandEffects
		output[index].CommandEffects = granted.RestrictClasses(allowed)
		if posture != 0 {
			afterPosture := granted.RestrictClasses(posture)
			output[index].HeldByPosture = granted &^ afterPosture
			if askMode {
				output[index].HeldByAskMode = afterPosture &^ output[index].CommandEffects
			}
		}
	}
	return output
}

// hasFolder is false where the folders cannot be read: the narrower reach holds.
func (m *Service) hasFolder(ctx context.Context, sess *api.Session) bool {
	if m == nil || sess == nil {
		return false
	}
	has, err := m.workspace.HasFolder(ctx, sess)
	return err == nil && has
}

// sessionCommandMode is the mode sess's commands run in. A worker the spawn has
// not created yet has no ID; it takes its parent chain's recorded mode, as the
// created worker will, and never the round binding of its parent.
func (m *Service) sessionCommandMode(ctx context.Context, sess *api.Session) (api.SessionMode, error) {
	if sess.IsWorkerChild() && strings.TrimSpace(sess.ID) == "" {
		return m.recordedCommandMode(ctx, strings.TrimSpace(sess.ParentSessionID))
	}
	return m.effectiveCommandMode(ctx, sess.ID)
}

func (m *Service) effectiveCommandMode(ctx context.Context, sessionID string) (api.SessionMode, error) {
	if mode, ok := hostctx.RoundMode(ctx, sessionID); ok {
		if mode != api.SessionModeAgent && mode != api.SessionModeAsk {
			return "", fmt.Errorf("unknown round session mode %q for %s", mode, sessionID)
		}
		return mode, nil
	}
	return m.recordedCommandMode(ctx, sessionID)
}

func (m *Service) recordedCommandMode(ctx context.Context, sessionID string) (api.SessionMode, error) {
	if m == nil || m.store == nil {
		return "", fmt.Errorf("session store required to read mode for %s", sessionID)
	}
	resolver, ok := m.store.(effectiveModeResolver)
	if !ok {
		return "", fmt.Errorf("session store does not resolve effective mode for %s", sessionID)
	}
	root, err := resolver.ResolveEffectiveMode(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("resolve effective mode for %s: %w", sessionID, err)
	}
	mode, err := root.WithModeIntent(nil)
	if err != nil {
		return "", fmt.Errorf("resolve mode intent for %s: %w", sessionID, err)
	}
	return mode, nil
}
