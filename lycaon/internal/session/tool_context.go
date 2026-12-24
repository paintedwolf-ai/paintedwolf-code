package session

import (
	"context"
	"path"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/session/instructions"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
)

type visibleChatLocationAnchorReader interface {
	VisibleChatLocationAnchors(ctx context.Context, sessionID string) ([]sourceledger.ChatLocation, error)
}

// SetSourceLedger wires source recording and history.
func (m *Host) SetSourceLedger(recorder sourceledger.Recorder, outsideReads sourceledger.ChatFileRecorder, history tools.SourceHistory, commands sourceledger.CommandWindowOpener, mutations tools.SourceGitMutations, checkpoints instructions.ReviewCheckpointer, observations *sourceledger.Inventory) {
	if m != nil {
		m.ToolContext.SetSourceLedger(recorder, outsideReads, history, commands, mutations, observations)
		m.Verification.SetSourceObservations(observations)
		m.Runner.Instructions.SetReviewCheckpointer(checkpoints)
		m.SourceBriefs.SetSources(history, checkpoints)
		m.ToolPolicy.SetSourceAuthorship(history.Authorship)
		if reader, ok := outsideReads.(visibleChatLocationAnchorReader); ok && reader != nil {
			m.Runner.Transcript.SetVisibleLocations(func(ctx context.Context, sessionID string) ([]navigationref.VisibleLocation, error) {
				anchors, err := reader.VisibleChatLocationAnchors(ctx, sessionID)
				if err != nil {
					return nil, err
				}
				out := make([]navigationref.VisibleLocation, 0, len(anchors))
				for _, anchor := range anchors {
					var hideDirs []string
					if anchor.Kind != sourceledger.ChatLocationFile && path.Base(path.Dir(anchor.Anchor)) == enginepaths.ScratchDirName {
						hideDirs = []string{enginepaths.ProgramTempDirName}
					}
					out = append(out, navigationref.VisibleLocation{
						LocationID: anchor.ID,
						Anchor:     anchor.Anchor,
						ExactFile:  anchor.Kind == sourceledger.ChatLocationFile,
						HideDirs:   hideDirs,
					})
				}
				return out, nil
			})
		} else {
			m.Runner.Transcript.SetVisibleLocations(nil)
		}
	}
}

// SetRecordedChanges supplies the file changes source history holds, by worker
// job and by call.
func (m *Host) SetRecordedChanges(changes *sourceledger.Store) {
	if m == nil || changes == nil {
		return
	}
	m.Workers.RecordedChanges = changes.JobChangeTools
	m.Workers.Summaries.SetRecordedChanges(changes.JobChangeTools)
	m.ToolContext.SetCallChanges(changes.CallChangedFiles)
}

// SetEditorDocuments wires the open-document view into every tool invocation,
// so a file the person has open is read and written as that document.

// SetAgentPresence installs the projection tool calls report file activity to.
func (m *Host) SetAgentPresence(tracker *agentpresence.Tracker) {
	if m != nil {
		m.Coordinator.Tools.Presence = tracker

		if tracker != nil {
			m.Chats.Naming.SetPresence(tracker)
		} else {
			m.Chats.Naming.SetPresence(nil)
		}
	}
}

// SetSourceMutations shares native effect journaling with project mutation recovery.
