package checkpointcontrol

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// agedStore shows every rewind row as older than any retention.
type agedStore struct{ Rewind }

const rowAge = 365 * 24 * time.Hour

func (s agedStore) CommittedRewindOperationsForSweep(ctx context.Context) ([]sessionstore.RewindOperationSweepItem, error) {
	rows, err := s.Rewind.CommittedRewindOperationsForSweep(ctx)
	for i := range rows {
		rows[i].CreatedAt = rows[i].CreatedAt.Add(-rowAge)
	}
	return rows, err
}

func (s agedStore) DeleteRewindOperation(ctx context.Context, id string, olderThan time.Time) error {
	return s.Rewind.DeleteRewindOperation(ctx, id, olderThan.Add(rowAge))
}

type refusingReferences struct {
	sessioncheckpoint.References
	anchor string
}

func (r refusingReferences) DropCheckpoint(ctx context.Context, session, anchor string) error {
	if anchor == r.anchor {
		return errors.New("the database refused the write")
	}
	return r.References.DropCheckpoint(ctx, session, anchor)
}

// A rewind's row stays for the next start until its journal and its saved files are gone, and one
// that cannot be cleaned up does not hold up the others.
func TestSweepKeepsARewindUntilItsFilesAreGone(t *testing.T) {
	for _, test := range []struct {
		name string
		// block makes the clean-up of the first rewind fail and returns its repair.
		block func(t *testing.T, r *Rewinds, rewinds, journal, anchor string) func()
		// othersGo reports that the second rewind can be cleaned up meanwhile.
		othersGo bool
		// kept reports that the first rewind's row outlives the blocked sweep.
		kept bool
	}{
		{name: "saved files cannot be removed", othersGo: true, kept: true, block: func(_ *testing.T, r *Rewinds, _, _, anchor string) func() {
			references := r.captures.references
			r.captures.references = refusingReferences{references, anchor}
			return func() { r.captures.references = references }
		}},
		{name: "journals cannot be reached", kept: true, block: func(t *testing.T, _ *Rewinds, rewinds, _, _ string) func() {
			aside := rewinds + "-aside"
			testutil.FailErr(t, "move journals", os.Rename(rewinds, aside))
			testutil.FailErr(t, "block journals", os.WriteFile(rewinds, nil, 0o600))
			return func() {
				testutil.FailErr(t, "unblock journals", os.Remove(rewinds))
				testutil.FailErr(t, "restore journals", os.Rename(aside, rewinds))
			}
		}},
		{name: "journal cannot be read", othersGo: true, block: func(t *testing.T, _ *Rewinds, _, journal, _ string) func() {
			testutil.FailErr(t, "damage journal", os.WriteFile(journal, []byte("{"), 0o600))
			return func() {}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newRewindRun(t)
			type committed struct{ operation, anchor, journal, saved string }
			var rewinds [2]committed
			for i := range rewinds {
				anchor := uuid.NewString()
				testutil.FailErr(t, "append anchor", run.rewinds.transcriptStore.(sessionstore.TranscriptRepository).AppendMessages(run.ctx, run.sessionID, api.Message{
					ID: anchor, Role: api.MessageRoleUser, Content: "no file changes",
					Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
				}))
				testutil.FailErr(t, "save checkpoint", run.rewinds.captures.SealPromptCheckpoint(run.ctx, run.sessionID, anchor))
				checkpoint, err := run.rewinds.captures.ForSession(run.ctx, run.sessionID)
				testutil.FailErr(t, "checkpoint store", err)
				operation := uuid.NewString()
				rel, err := sessioncheckpoint.JournalRelPath(checkpoint.ProjectDir(), operation)
				testutil.FailErr(t, "journal location", err)
				journal := filepath.Join(run.rewinds.captures.dataDir, rel)
				_, err = run.rewinds.executeRewind(run.ctx, checkpoint, run.sessionID, operation, rewindInputDigest(run.sessionID, anchor), run.sessionID, anchor, []string{anchor}, controlPreviewDigest(t, run.rewinds, run.ctx, run.sessionID, anchor), &RewindResult{})
				testutil.FailErr(t, "commit rewind", err)
				// The engine stopped before any clean-up.
				testutil.FailErr(t, "keep journal folder", os.MkdirAll(filepath.Dir(journal), 0o700))
				testutil.FailErr(t, "keep journal", os.WriteFile(journal, []byte("{}"), 0o600))
				saved := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(journal))), "anchors", run.sessionID, anchor)
				rewinds[i] = committed{operation, anchor, journal, saved}
				for _, path := range []string{journal, saved} {
					_, err := os.Stat(path)
					testutil.FailErr(t, "files left behind", err)
				}
			}
			run.rewinds.rewindStore = agedStore{run.rewinds.rewindStore}
			expect := func(when string, r committed, kept bool) {
				t.Helper()
				row, err := run.rewinds.rewindStore.GetRewindOperation(run.ctx, r.operation)
				testutil.FailErr(t, "read row", err)
				if (row != nil) != kept {
					t.Errorf("%s: row = %+v, want kept = %t", when, row, kept)
				}
				if kept {
					return
				}
				for _, path := range []string{filepath.Dir(r.journal), r.saved} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%s: %s is left without a row: %v", when, path, err)
					}
				}
			}
			first := rewinds[0]
			repair := test.block(t, run.rewinds, filepath.Dir(filepath.Dir(first.journal)), first.journal, first.anchor)
			if err := run.rewinds.RecoverRewinds(run.ctx); (err != nil) != test.kept {
				t.Errorf("sweep returned %v, want an error = %t", err, test.kept)
			}
			expect("blocked", first, test.kept)
			expect("blocked", rewinds[1], !test.othersGo)
			repair()
			testutil.FailErr(t, "sweep after repair", run.rewinds.RecoverRewinds(run.ctx))
			for _, rewind := range rewinds {
				expect("repaired", rewind, false)
			}
		})
	}
}
