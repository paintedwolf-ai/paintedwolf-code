package checkpointcontrol

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRelocatedRewindRecoveryLeavesOriginalInstallationUntouched(t *testing.T) {
	for _, phase := range []sessionstore.RewindStatus{sessionstore.RewindPrepared, sessionstore.RewindApplying, sessionstore.RewindFilesApplied} {
		for _, originalPresent := range []bool{false, true} {
			t.Run(string(phase)+map[bool]string{false: "/original absent", true: "/original present"}[originalPresent], func(t *testing.T) {
				mgr, journal, path := prepareJournalFixture(t)
				if phase == sessionstore.RewindFilesApplied {
					_, err := journal.Apply()
					testutil.FailErr(t, "apply before interruption", err)
				}
				if phase == sessionstore.RewindApplying {
					journal.Phase = sessioncheckpoint.PhaseApplying
					testutil.FailErr(t, "record applying phase", journal.Write())
				}
				op := sessionstore.RewindOperation{ID: journal.ID, SessionID: journal.TranscriptID, AnchorMessageID: journal.AnchorMessageID, ProjectDir: journal.ProjectDir, InputDigest: rewindInputDigest(journal.TranscriptID, journal.AnchorMessageID)}
				testutil.FailErr(t, "prepare receipt", mgr.rewindStore.PrepareRewind(t.Context(), op))
				if phase != sessionstore.RewindPrepared {
					testutil.FailErr(t, "record phase", mgr.rewindStore.SetRewindPhase(t.Context(), op.ID, phase, ""))
				}
				original := journalPath(t, mgr, journal)
				before, err := os.ReadFile(original)
				testutil.FailErr(t, "read original", err)
				destination := t.TempDir()
				rel, err := sessioncheckpoint.JournalRelPath(op.ProjectDir, op.ID)
				testutil.FailErr(t, "locate journal", err)
				relocated := filepath.Join(destination, rel)
				testutil.FailErr(t, "create destination", os.MkdirAll(filepath.Dir(relocated), 0700))
				testutil.FailErr(t, "copy journal", os.WriteFile(relocated, before, 0600))
				if !originalPresent {
					testutil.FailErr(t, "remove original journal", os.Remove(original))
				}
				mgr.captures.dataDir = destination
				for boot := 0; boot < 2; boot++ {
					testutil.FailErr(t, "recover relocated rewind", mgr.RecoverRewindsForSession(t.Context(), op.SessionID))
				}
				row, err := mgr.rewindStore.GetRewindOperation(t.Context(), op.ID)
				testutil.FailErr(t, "read receipt", err)
				wantStatus, wantBytes := sessionstore.RewindRolledBack, "after"
				if phase == sessionstore.RewindFilesApplied {
					wantStatus, wantBytes = sessionstore.RewindCommitted, "before"
				}
				current, err := os.ReadFile(path)
				testutil.FailErr(t, "read project", err)
				if row.Status != wantStatus || string(current) != wantBytes {
					t.Fatalf("receipt=%+v, bytes=%q", row, current)
				}
				if originalPresent {
					after, err := os.ReadFile(original)
					testutil.FailErr(t, "read untouched original", err)
					if !bytes.Equal(before, after) {
						t.Fatal("recovery changed original journal")
					}
				}
			})
		}
	}
}

func TestUnreadableRewindRemainsPendingAcrossBoots(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "identity mismatch"}[corrupt], func(t *testing.T) {
			mgr, journal, _ := prepareJournalFixture(t)
			op := sessionstore.RewindOperation{ID: journal.ID, SessionID: journal.TranscriptID, AnchorMessageID: journal.AnchorMessageID, ProjectDir: journal.ProjectDir, InputDigest: rewindInputDigest(journal.TranscriptID, journal.AnchorMessageID)}
			testutil.FailErr(t, "prepare receipt", mgr.rewindStore.PrepareRewind(t.Context(), op))
			if corrupt {
				journal.TranscriptID = "wrong-session"
				testutil.FailErr(t, "replace journal identity", journal.Write())
			} else {
				testutil.FailErr(t, "remove journal", os.Remove(journalPath(t, mgr, journal)))
			}
			for boot := 0; boot < 2; boot++ {
				if err := mgr.RecoverRewindsForSession(t.Context(), op.SessionID); err == nil {
					t.Fatal("unreadable journal admitted")
				}
				row, err := mgr.rewindStore.GetRewindOperation(t.Context(), op.ID)
				testutil.FailErr(t, "read pending receipt", err)
				if row.Status != "prepared" {
					t.Fatalf("unresolved journal became terminal: %s", row.Status)
				}
			}
		})
	}
}
