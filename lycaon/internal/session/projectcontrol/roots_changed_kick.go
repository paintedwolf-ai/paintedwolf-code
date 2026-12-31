package projectcontrol

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

type latestAnchorProbe interface {
	HasLatest(sessionID string, id anchor.ID) bool
}

type droppableAnchors interface {
	Drop(sessionID string, id anchor.ID)
}

type pendingRootBaseline struct {
	roots        []projectroot.RootRef
	activeRootID string
}

// EnqueueRootsChangedKick records a project root change and queues one
// notice per open session of the project for its next turn boundary. If
// another change arrives before that turn runs, the pending notice is
// extended from the session's pre-change baseline rather than adding a
// second. The notice fires when and only when the (id, label) root set the
// model addresses folders by changes, or the session's active folder
// changes; a host path move under an unchanged ID and label records history
// and notifies nothing. An unchanged root set records and notifies nothing.
//
// A chat whose prompt does not show the folders would never hear of a change
// that a restart dropped from its queue, so it gets the notice saved at once.
// The caller holds the project, and with it every chat, at rest.
func (m *Service) EnqueueRootsChangedKick(ctx context.Context, projectID string, before, after []projectroot.RootRef) {
	m.rootsChanged(ctx, projectID, before, after, false)
}

// QueueFolderRemoval does the same for a removed folder, except that the record
// of the removal tells the chats, since it outlives a restart. A notice that
// already waits for a chat keeps only its other changes.
func (m *Service) QueueFolderRemoval(ctx context.Context, projectID string, before, after []projectroot.RootRef) {
	m.rootsChanged(ctx, projectID, before, after, true)
}

func (m *Service) rootsChanged(ctx context.Context, projectID string, before, after []projectroot.RootRef, removal bool) {
	if m == nil {
		return
	}
	if m.processes != nil && len(before) > 0 {
		remaining := make(map[string]struct{}, len(after))
		for _, r := range after {
			remaining[r.ID] = struct{}{}
		}
		for _, r := range before {
			if _, ok := remaining[r.ID]; !ok {
				if err := m.stopCommands(ctx, projectID, bgprocess.Folder{RootID: r.ID, Dir: r.Path}, bgprocess.TerminationRootDetached, nil); err != nil {
					slog.WarnContext(ctx, "stop commands under a removed folder", "project_id", projectID, "error", err)
				}
			}
		}
	}
	change, changed := m.rootHistory.Record(projectID, before, after)
	if !changed || (m.sessionStore == nil) || m.anchors == nil {
		return
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return
	}
	probe, hasProbe := m.anchors.(latestAnchorProbe)
	for _, sess := range sessions {
		if sess == nil || sess.ProjectID != projectID {
			continue
		}
		priorActiveRootID := sess.WorkspaceRootID
		if prevRoot, ok := m.reassignedFromRoot.LoadAndDelete(sess.ID); ok {
			priorActiveRootID = prevRoot.(string)
		}
		recorded := removal && !sess.IsWorkerChild()
		if data, visible := folderChange(sess, change, before, after, priorActiveRootID); visible && !recorded && !m.promptListsFolders(ctx, sess) {
			err := m.notices.SaveNotice(ctx, sess.ID, uuid.NewString(), anchor.ProjectRootsChanged, data)
			if err == nil {
				continue
			}
			slog.WarnContext(ctx, "queue a folder change that could not be saved", "session_id", sess.ID, "error", err)
		}
		baseline := pendingRootBaseline{
			roots:        before,
			activeRootID: priorActiveRootID,
		}
		if hasProbe && probe.HasLatest(sess.ID, anchor.ProjectRootsChanged) {
			if saved, ok := m.pendingRootBaselines.Load(sess.ID); ok {
				baseline = saved.(pendingRootBaseline)
			}
			if recorded {
				baseline.roots = withoutRemoved(baseline.roots, before, after)
				m.pendingRootBaselines.Store(sess.ID, baseline)
			}
		} else if recorded {
			m.pendingRootBaselines.Delete(sess.ID)
			continue
		} else {
			m.pendingRootBaselines.Store(sess.ID, pendingRootBaseline{
				roots:        append([]projectroot.RootRef(nil), before...),
				activeRootID: priorActiveRootID,
			})
		}
		sessionChange := change
		if !slices.Equal(baseline.roots, before) {
			sessionChange = projectroot.DiffRoots(baseline.roots, after)
			sessionChange.Generation = change.Generation
		}
		data, visible := folderChange(sess, sessionChange, baseline.roots, after, baseline.activeRootID)
		if !visible {
			m.pendingRootBaselines.Delete(sess.ID)
			if drop, ok := m.anchors.(droppableAnchors); ok {
				drop.Drop(sess.ID, anchor.ProjectRootsChanged)
			}
			continue
		}
		m.anchors.Emit(ctx, sess.ID, anchor.ProjectRootsChanged, anchor.Envelope{Vars: data})
	}
}

// withoutRemoved drops from roots the folders that before has and after lacks.
func withoutRemoved(roots, before, after []projectroot.RootRef) []projectroot.RootRef {
	return slices.DeleteFunc(slices.Clone(roots), func(root projectroot.RootRef) bool {
		_, had := projectroot.RootRefByID(before, root.ID)
		_, has := projectroot.RootRefByID(after, root.ID)
		return had && !has
	})
}

// folderChange returns what the notice of a change says to one chat, and whether
// the chat can see any of it. priorRootID was the chat's folder before.
func folderChange(sess *api.Session, change projectroot.RootChange, before, after []projectroot.RootRef, priorRootID string) (map[string]any, bool) {
	prevFolder, prevOK := sessionFolder(before, priorRootID)
	newFolder, newOK := sessionFolder(after, sess.WorkspaceRootID)
	folderChanged := prevOK != newOK ||
		prevFolder.ID != newFolder.ID ||
		prevFolder.Label != newFolder.Label ||
		prevFolder.Variable != newFolder.Variable
	if !change.ModelVisible() && !folderChanged {
		return nil, false
	}
	data := prompts.RootsChangedKickData(change, after, sess.WorkspaceRootID)
	if folderChanged && newOK {
		data["session_folder_changed"] = map[string]any{"label": newFolder.Label, "variable": newFolder.Variable}
	}
	return data, true
}

// sessionFolder resolves the session's active folder by ID, falling back to
// the primary root when the ID is empty or no longer attached. The second
// return reports whether any folder resolves at all.
func sessionFolder(roots []projectroot.RootRef, activeRootID string) (projectroot.RootRef, bool) {
	if r, err := projectroot.ActiveRoot(roots, activeRootID); err == nil {
		return r, true
	}
	if r, err := projectroot.PrimaryRoot(roots); err == nil {
		return r, true
	}
	return projectroot.RootRef{}, false
}

// ObserveSessionPosture records a session's effective approval posture and
// queues one posture-change notice for its next turn boundary when a change
// from its previously observed posture alters whether writes outside the
// project ask first. Repeated changes before that turn runs coalesce against
// the session's pre-change baseline, and reverting to the same outside-folder
// write behavior drops the pending notice.
func (m *Service) ObserveSessionPosture(ctx context.Context, sessionID string, current gate.Posture) {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || sessionID == "" {
		return
	}
	prevAny, hadPrev := m.lastSessionPosture.Swap(sessionID, current)
	if !hadPrev || m.anchors == nil {
		return
	}
	probe, hasProbe := m.anchors.(latestAnchorProbe)
	if hasProbe && !probe.HasLatest(sessionID, anchor.ProjectPostureChanged) {
		m.pendingPostureBaselines.Delete(sessionID)
		m.pendingExternalBaselines.Delete(sessionID)
	}
	before := prevAny.(gate.Posture)
	if before == current {
		return
	}
	baseline := before
	if hasProbe && probe.HasLatest(sessionID, anchor.ProjectPostureChanged) {
		if saved, ok := m.pendingPostureBaselines.Load(sessionID); ok {
			baseline = saved.(gate.Posture)
		} else if prompts.PostureChangedKickNeeded(before, current) {
			m.pendingPostureBaselines.Store(sessionID, before)
		}
	} else if prompts.PostureChangedKickNeeded(before, current) {
		m.pendingPostureBaselines.Store(sessionID, before)
	}
	if !prompts.PostureChangedKickNeeded(baseline, current) {
		m.pendingPostureBaselines.Delete(sessionID)
		externalChanged := false
		if savedExt, ok := m.pendingExternalBaselines.Load(sessionID); ok {
			if curExt, ok := m.lastSessionExternalHidden.Load(sessionID); ok {
				externalChanged = savedExt.(bool) != curExt.(bool)
			}
		}
		if !externalChanged {
			if drop, ok := m.anchors.(droppableAnchors); ok {
				drop.Drop(sessionID, anchor.ProjectPostureChanged)
			}
			return
		}
		data := map[string]any{"command_external_changed": true}
		m.anchors.Emit(ctx, sessionID, anchor.ProjectPostureChanged, anchor.Envelope{Vars: data})
		return
	}
	data := map[string]any{}
	if savedExt, ok := m.pendingExternalBaselines.Load(sessionID); ok {
		if curExt, ok := m.lastSessionExternalHidden.Load(sessionID); ok && savedExt.(bool) != curExt.(bool) {
			data["command_external_changed"] = true
		}
	}
	m.anchors.Emit(ctx, sessionID, anchor.ProjectPostureChanged, anchor.Envelope{Vars: data})
}

// ObserveSessionCommandExternal records whether the explicit external selector
// is hidden for sessionID and queues or updates the session's
// project.posture.changed notice when external selector visibility flips
// between turns. Repeated toggles before the next turn coalesce against the
// pre-change baseline, and reverting to the baseline visibility drops the
// pending notice when outside-folder write review is also unchanged.
func (m *Service) ObserveSessionCommandExternal(ctx context.Context, sessionID string, currentPosture gate.Posture, currentHidden bool) {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || sessionID == "" {
		return
	}
	prevAny, hadPrev := m.lastSessionExternalHidden.Swap(sessionID, currentHidden)
	if !hadPrev || m.anchors == nil {
		return
	}
	probe, hasProbe := m.anchors.(latestAnchorProbe)
	if hasProbe && !probe.HasLatest(sessionID, anchor.ProjectPostureChanged) {
		m.pendingPostureBaselines.Delete(sessionID)
		m.pendingExternalBaselines.Delete(sessionID)
	}
	beforeHidden := prevAny.(bool)
	if beforeHidden == currentHidden {
		return
	}
	baselineHidden := beforeHidden
	if hasProbe && probe.HasLatest(sessionID, anchor.ProjectPostureChanged) {
		if saved, ok := m.pendingExternalBaselines.Load(sessionID); ok {
			baselineHidden = saved.(bool)
		} else {
			m.pendingExternalBaselines.Store(sessionID, beforeHidden)
		}
	} else {
		m.pendingExternalBaselines.Store(sessionID, beforeHidden)
	}
	postureChanged := false
	if savedPosture, ok := m.pendingPostureBaselines.Load(sessionID); ok {
		postureChanged = prompts.PostureChangedKickNeeded(savedPosture.(gate.Posture), currentPosture)
	}
	if baselineHidden == currentHidden && !postureChanged {
		m.pendingExternalBaselines.Delete(sessionID)
		if drop, ok := m.anchors.(droppableAnchors); ok {
			drop.Drop(sessionID, anchor.ProjectPostureChanged)
		}
		return
	}
	data := map[string]any{}
	if baselineHidden != currentHidden {
		data["command_external_changed"] = true
	}
	m.anchors.Emit(ctx, sessionID, anchor.ProjectPostureChanged, anchor.Envelope{Vars: data})
}

// EnqueuePostureChangedKick queues one posture-change notice per open session
// of the project for its next turn boundary when the change alters whether
// writes outside the project ask first. Repeated changes before that turn runs
// coalesce against the session's pre-change baseline, and reverting to the
// same outside-folder write behavior drops the pending notice.
func (m *Service) EnqueuePostureChangedKick(ctx context.Context, projectID string, before, after gate.Posture) {
	if m == nil || (m.sessionStore == nil) || m.anchors == nil || before == after {
		return
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return
	}
	for _, sess := range sessions {
		if sess == nil || (projectID != "" && sess.ProjectID != projectID) {
			continue
		}
		m.lastSessionPosture.Store(sess.ID, before)
		m.ObserveSessionPosture(ctx, sess.ID, after)
	}
}
