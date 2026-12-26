package checkpointcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/stoptest"
)

// The end of the process at any step of a rewind leaves files and chat both old or both new, and a
// rewind that told its caller it failed is never made later.
func TestProcessEndDuringRewind(t *testing.T) {
	refused := errors.New("the database refused the write")
	for _, test := range []struct {
		name   string
		settle error
		commit func(cancel func(), commit func() (int, error)) (int, error)
	}{
		{name: "commit", commit: func(_ func(), commit func() (int, error)) (int, error) { return commit() }},
		{name: "commit reported as failed", commit: func(_ func(), commit func() (int, error)) (int, error) {
			_, err := commit()
			return 0, errors.Join(refused, err)
		}},
		{name: "commit refused", commit: func(func(), func() (int, error)) (int, error) { return 0, refused }},
		{name: "commit and row refused", settle: refused, commit: func(func(), func() (int, error)) (int, error) { return 0, refused }},
		{name: "caller gone at commit", commit: func(cancel func(), commit func() (int, error)) (int, error) {
			cancel()
			return commit()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			stoptest.EachStep(t, stoptest.Operation[*rewindRun, foundRewind]{
				Prepare: func(t *testing.T, dir string) {
					run := newRewindRunIn(t, dir)
					raw, err := json.Marshal(run.storedRun)
					testutil.FailErr(t, "encode run", err)
					testutil.FailErr(t, "keep run", os.WriteFile(filepath.Join(dir, "run.json"), raw, 0o600))
				},
				Open: func(t *testing.T, dir string) *rewindRun {
					rewinds, repository, _, _ := openRewindControlFixture(t, dir)
					raw, err := os.ReadFile(filepath.Join(dir, "run.json"))
					testutil.FailErr(t, "read run", err)
					var stored storedRun
					testutil.FailErr(t, "decode run", json.Unmarshal(raw, &stored))
					return bindRewindRun(t, dir, rewinds, repository, stored)
				},
				Run: func(run *rewindRun) error {
					ctx, cancel := context.WithCancel(run.ctx)
					defer cancel()
					return run.execute(ctx, &refusingStore{settle: test.settle, commit: func(commit func() (int, error)) (int, error) {
						return test.commit(cancel, commit)
					}})
				},
				Start: func(run *rewindRun) error {
					// The engine settles single file changes before the rewinds that made them.
					mutations := run.rewinds.sourceRewinds.Mutations.(*projectsource.SourceMutationService)
					if err := mutations.Recover(run.ctx); err != nil {
						return err
					}
					return run.rewinds.RecoverRewinds(run.ctx)
				},
				Observe: func(_ *testing.T, run *rewindRun) foundRewind { return run.found() },
				Before:  beforeRewind,
				Decided: rewound,
			})
		})
	}
}
