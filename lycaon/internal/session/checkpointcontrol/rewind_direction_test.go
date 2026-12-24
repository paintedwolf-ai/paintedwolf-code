package checkpointcontrol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// engineStop ends the rewind's goroutine at its nth point, as the end of the process does.
type engineStop struct {
	at, seen int
	stopped  bool
}

func (s *engineStop) point() {
	if s.seen == s.at {
		s.stopped = true
		runtime.Goexit()
	}
	s.seen++
}

type stoppingStore struct {
	Rewind
	stop   *engineStop
	commit func(func() (int, error)) (int, error)
	settle error
}

func (s *stoppingStore) PrepareRewind(ctx context.Context, op sessionstore.RewindOperation) error {
	s.stop.point()
	err := s.Rewind.PrepareRewind(ctx, op)
	s.stop.point()
	return err
}

func (s *stoppingStore) SetRewindPhase(ctx context.Context, id string, status sessionstore.RewindStatus, detail string) error {
	s.stop.point()
	if s.settle != nil && status == sessionstore.RewindRolledBack {
		return s.settle
	}
	err := s.Rewind.SetRewindPhase(ctx, id, status, detail)
	s.stop.point()
	return err
}

func (s *stoppingStore) CommitRewind(ctx context.Context, id, sessionID, anchor string, response api.RewindSessionResponse) (int, error) {
	s.stop.point()
	removed, err := s.commit(func() (int, error) { return s.Rewind.CommitRewind(ctx, id, sessionID, anchor, response) })
	s.stop.point()
	return removed, err
}

type stoppingEffects struct {
	sourceeffect.Journal
	stop *engineStop
}

type stoppingEffect struct {
	sourceeffect.Pending
	stop *engineStop
}

func (e stoppingEffects) PrepareEffect(ctx context.Context, plan sourceeffect.Plan) (sourceeffect.Pending, error) {
	e.stop.point()
	pending, err := e.Journal.PrepareEffect(ctx, plan)
	if err != nil {
		return nil, err
	}
	return stoppingEffect{pending, e.stop}, nil
}

func (e stoppingEffect) Finish(ctx context.Context, cause error) error {
	e.stop.point()
	err := e.Pending.Finish(ctx, cause)
	e.stop.point()
	return err
}

// stoppingDocuments reads the store with the caller's context before each phase, as the editor does.
type stoppingDocuments struct{ stop *engineStop }

func (d stoppingDocuments) run(ctx context.Context, effect func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := effect()
	d.stop.point()
	return err
}

func (d stoppingDocuments) WithSourceRewind(ctx context.Context, _ *project.Project, _ []sourceledger.RewindFile, effect func() error) error {
	return d.run(ctx, effect)
}

func (d stoppingDocuments) RecoverSourceRewind(ctx context.Context, _ *project.Project, _ []sourceledger.RewindFile, effect func() error) error {
	return d.run(ctx, effect)
}

func (d stoppingDocuments) RollbackSourceRewind(ctx context.Context, _ *project.Project, _ []sourceledger.RewindFile, effect func() error) error {
	return d.run(ctx, effect)
}

func (stoppingDocuments) ResolveSourceRewind(context.Context, *project.Project, string, []string, *sourceledger.RewindPlan) error {
	return nil
}

func (stoppingDocuments) CheckSourceRewind(context.Context, *project.Project, []sourceledger.RewindFile) ([]sourceledger.RewindIssue, error) {
	return nil, nil
}

// rewindRun is one chat whose last turn changed two files, and one rewind of that turn.
type rewindRun struct {
	t         *testing.T
	ctx       context.Context
	rewinds   *Rewinds
	sessionID string
	anchor    string
	operation string
	digest    string
	files     []string
}

func newRewindRun(t *testing.T) *rewindRun {
	t.Helper()
	rewinds, repository, ledger, sessionID, root := newRewindControlFixture(t)
	person, err := repository.People.HostOwner(t.Context())
	testutil.FailErr(t, "read host person", err)
	run := &rewindRun{t: t, ctx: people.WithCaller(t.Context(), person), rewinds: rewinds, sessionID: sessionID, anchor: uuid.NewString(), operation: uuid.NewString()}
	testutil.FailErr(t, "append anchor", repository.Transcript.AppendMessages(run.ctx, sessionID, api.Message{
		ID: run.anchor, Role: api.MessageRoleUser, Content: "change files",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
	}))
	p, err := rewinds.rewindProject(run.ctx, sessionID)
	testutil.FailErr(t, "resolve project", err)
	turn, err := repository.Transcript.ReadSourceTurn(run.ctx, sessionID, 0)
	testutil.FailErr(t, "resolve turn", err)
	for _, name := range []string{"first.txt", "second.txt"} {
		path := filepath.Join(root, name)
		testutil.FailErr(t, "write turn result", os.WriteFile(path, []byte("after"), 0o640))
		testutil.FailErr(t, "record source effect", ledger.Record(run.ctx, sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: p.Roots[0].ID, Path: name}, ProjectID: p.ID, Op: api.SourceChangeOpWrite,
			Origin: api.SourceChangeOriginAgent, SessionID: sessionID, Turn: turn.Number, Before: []byte("before"), After: []byte("after"),
		}))
		run.files = append(run.files, path)
	}
	rewinds.runtime.ResetWorkers = func(context.Context, *api.Session, string) {}
	rewinds.runtime.ResetCoordinator = func(context.Context, string) {}
	rewinds.runtime.ResetTurnLedgers = func(string, string) {}
	rewinds.runtime.ResetProgress = func(string) {}
	rewinds.runtime.ResetQueue = func(context.Context, string) {}
	run.digest = controlPreviewDigest(t, rewinds, run.ctx, sessionID, run.anchor)
	return run
}

// execute runs the rewind until it returns or the engine stops.
func (r *rewindRun) execute(ctx context.Context, store *stoppingStore) error {
	engine := *r.rewinds
	store.Rewind = r.rewinds.rewindStore
	engine.rewindStore = store
	engine.prompt = &promptstate.MutexRegistry{}
	engine.sourceRewinds = &sourcerewind.Service{
		Planner:   r.rewinds.sourceRewinds.Planner,
		Mutations: stoppingEffects{r.rewinds.sourceRewinds.Mutations, store.stop},
		Documents: stoppingDocuments{store.stop},
	}
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		_, err = engine.RewindToPrompt(ctx, r.operation, r.sessionID, r.anchor, r.digest)
	}()
	<-done
	return err
}

func (r *rewindRun) restart() {
	r.t.Helper()
	engine := *r.rewinds
	engine.prompt = &promptstate.MutexRegistry{}
	testutil.FailErr(r.t, "recover rewinds at start", engine.RecoverRewinds(r.ctx))
}

func (r *rewindRun) row() *sessionstore.RewindOperation {
	r.t.Helper()
	row, err := r.rewinds.rewindStore.GetRewindOperation(r.ctx, r.operation)
	testutil.FailErr(r.t, "read rewind row", err)
	return row
}

// goesForward is what the records on disk say: committed, or every file is written.
func (r *rewindRun) goesForward() bool {
	r.t.Helper()
	row := r.row()
	if row == nil || row.Status == sessionstore.RewindCommitted {
		return row != nil
	}
	journal, err := sessioncheckpoint.LoadOperationJournal(r.rewinds.captures.dataDir, *row)
	testutil.FailErr(r.t, "read rewind journal", err)
	return journal.Source.Phase == sourcerewind.PhaseFilesApplied
}

func (r *rewindRun) expect(when string, rewound bool) {
	r.t.Helper()
	content, messages := "after", 1
	if rewound {
		content, messages = "before", 0
	}
	for _, path := range r.files {
		raw, err := os.ReadFile(path)
		testutil.FailErr(r.t, "read project file", err)
		if string(raw) != content {
			r.t.Errorf("%s: %s holds %q, want %q", when, filepath.Base(path), raw, content)
		}
	}
	kept, err := r.rewinds.transcriptStore.GetMessages(r.ctx, r.sessionID)
	testutil.FailErr(r.t, "read chat", err)
	if len(kept) != messages {
		r.t.Errorf("%s: the chat has %d messages, want %d", when, len(kept), messages)
	}
}

// Files and chat are both old or both new after a stop at any point of a rewind and a restart. The
// journal decides which, and what a caller was told holds for every later start.
func TestInterruptedRewindEndsWhereItsJournalStands(t *testing.T) {
	refused := errors.New("the database refused the write")
	for _, test := range []struct {
		name    string
		rewound bool
		settle  error
		commit  func(cancel func(), commit func() (int, error)) (int, error)
	}{
		{name: "commit", rewound: true, commit: func(_ func(), commit func() (int, error)) (int, error) { return commit() }},
		{name: "commit reported as failed", rewound: true, commit: func(_ func(), commit func() (int, error)) (int, error) {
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
			finished := false
			for at := 0; !finished; at++ {
				if at == 100 {
					t.Fatal("the rewind did not finish")
				}
				t.Run(fmt.Sprintf("stop %d", at), func(t *testing.T) {
					run := newRewindRun(t)
					ctx, cancel := context.WithCancel(run.ctx)
					defer cancel()
					stop := &engineStop{at: at}
					err := run.execute(ctx, &stoppingStore{stop: stop, settle: test.settle, commit: func(commit func() (int, error)) (int, error) {
						return test.commit(cancel, commit)
					}})
					finished = !stop.stopped
					rewound := run.goesForward()
					if finished {
						if (err == nil) != test.rewound {
							t.Errorf("rewind returned %v, want success = %t", err, test.rewound)
						}
						if test.settle != nil && !errors.Is(err, test.settle) {
							t.Errorf("rewind returned %v, want the refused row write in it", err)
						}
						rewound = test.rewound
						run.expect("returned", rewound)
					}
					for start := 1; start <= 2; start++ {
						run.restart()
						run.expect(fmt.Sprintf("start %d", start), rewound)
					}
					want := sessionstore.RewindRolledBack
					if rewound {
						want = sessionstore.RewindCommitted
					}
					if row := run.row(); row != nil && row.Status != want {
						t.Errorf("row is %s, want %s", row.Status, want)
					}
				})
			}
		})
	}
}
