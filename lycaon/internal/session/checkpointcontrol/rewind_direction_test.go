package checkpointcontrol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// refusingStore is the rewinds' store with answers of its own.
type refusingStore struct {
	Rewind
	commit       func(func() (int, error)) (int, error)
	settle, read error
}

func (s *refusingStore) GetRewindOperation(ctx context.Context, id string) (*sessionstore.RewindOperation, error) {
	op, err := s.Rewind.GetRewindOperation(ctx, id)
	if op != nil && s.read != nil {
		return nil, s.read
	}
	return op, err
}

func (s *refusingStore) SettleRewind(ctx context.Context, id string, status sessionstore.RewindStatus, detail string) error {
	if s.settle != nil {
		return s.settle
	}
	return s.Rewind.SettleRewind(ctx, id, status, detail)
}

func (s *refusingStore) CommitRewind(ctx context.Context, id, sessionID, anchor string, response api.RewindSessionResponse) (int, error) {
	return s.commit(func() (int, error) { return s.Rewind.CommitRewind(ctx, id, sessionID, anchor, response) })
}

// callerDocuments reads with the caller's context before each phase, as the editor does.
type callerDocuments struct{}

func (callerDocuments) run(ctx context.Context, effect func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return effect()
}

func (d callerDocuments) WithSourceRewind(ctx context.Context, _ *project.Project, _ []sourceledger.RewindFile, effect func() error) error {
	return d.run(ctx, effect)
}

func (d callerDocuments) RecoverSourceRewind(ctx context.Context, _ *project.Project, _ []sourceledger.RewindFile, effect func() error) error {
	return d.run(ctx, effect)
}

func (d callerDocuments) RollbackSourceRewind(ctx context.Context, _ *project.Project, _ []sourceledger.RewindFile, effect func() error) error {
	return d.run(ctx, effect)
}

func (callerDocuments) ResolveSourceRewind(context.Context, *project.Project, string, []string, *sourceledger.RewindPlan) error {
	return nil
}

func (callerDocuments) CheckSourceRewind(context.Context, *project.Project, []sourceledger.RewindFile) ([]sourceledger.RewindIssue, error) {
	return nil, nil
}

// storedRun is one chat whose last turn changed two files, and one rewind of that turn.
type storedRun struct {
	SessionID, Anchor, Operation, Digest string
}

type rewindRun struct {
	storedRun
	t       *testing.T
	ctx     context.Context
	rewinds *Rewinds
	root    string
}

// turnChange is one file as the turn found it and left it. Rewinding a creation deletes the file and
// giving that up creates it again, so these kinds stand for a deletion too.
type turnChange struct {
	op            api.SourceChangeOp
	from, path    string
	before, after string
}

var turnChanges = []turnChange{
	{op: api.SourceChangeOpWrite, path: "edited.txt", before: "before", after: "after"},
	{op: api.SourceChangeOpCreate, path: "created.txt", after: "new"},
	{op: api.SourceChangeOpRename, from: "old-name.txt", path: "new-name.txt", before: "moved", after: "moved"},
}

// changedPaths are the names that the turn gave content or took it from. A rename does both.
func changedPaths() []string {
	var paths []string
	for _, change := range turnChanges {
		paths = append(paths, change.path)
		if change.from != "" {
			paths = append(paths, change.from)
		}
	}
	slices.Sort(paths)
	return paths
}

func newRewindRun(t *testing.T) *rewindRun {
	t.Helper()
	return newRewindRunIn(t, t.TempDir())
}

func newRewindRunIn(t *testing.T, dir string) *rewindRun {
	t.Helper()
	rewinds, repository, ledger, sessionID, _ := newRewindControlFixtureIn(t, dir)
	run := bindRewindRun(t, dir, rewinds, repository, storedRun{SessionID: sessionID, Anchor: uuid.NewString(), Operation: uuid.NewString()})
	testutil.FailErr(t, "append anchor", repository.Transcript.AppendMessages(run.ctx, sessionID, api.Message{
		ID: run.Anchor, Role: api.MessageRoleUser, Content: "change files",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
	}))
	p, err := rewinds.rewindProject(run.ctx, sessionID)
	testutil.FailErr(t, "resolve project", err)
	turn, err := repository.Transcript.ReadSourceTurn(run.ctx, sessionID, 0)
	testutil.FailErr(t, "resolve turn", err)
	for _, change := range turnChanges {
		testutil.FailErr(t, "write turn result", os.WriteFile(filepath.Join(run.root, change.path), []byte(change.after), 0o640))
		record := sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: p.Roots[0].ID, Path: change.path}, ProjectID: p.ID, Op: change.op,
			Origin: api.SourceChangeOriginAgent, SessionID: sessionID, Turn: turn.Number, After: []byte(change.after),
		}
		if change.op != api.SourceChangeOpCreate {
			record.Before = []byte(change.before)
		}
		if change.from != "" {
			record.FromRootID, record.FromPath = p.Roots[0].ID, change.from
		}
		testutil.FailErr(t, "record source effect", ledger.Record(run.ctx, record))
	}
	run.Digest = controlPreviewDigest(t, rewinds, run.ctx, sessionID, run.Anchor)
	return run
}

func bindRewindRun(t *testing.T, dir string, rewinds *Rewinds, repository *sessionstore.Repositories, stored storedRun) *rewindRun {
	t.Helper()
	person, err := repository.People.HostOwner(t.Context())
	testutil.FailErr(t, "read host person", err)
	rewinds.runtime.ResetWorkers = func(context.Context, *api.Session, string) {}
	rewinds.runtime.ResetCoordinator = func(context.Context, string) {}
	rewinds.runtime.ResetTurnLedgers = func(string, string) {}
	rewinds.runtime.ResetProgress = func(string) {}
	rewinds.runtime.ResetQueue = func(context.Context, string) {}
	return &rewindRun{storedRun: stored, t: t, ctx: people.WithCaller(t.Context(), person), rewinds: rewinds, root: rewindFixtureProject(dir)}
}

// execute asks for the rewind of an engine whose store answers as given.
func (r *rewindRun) execute(ctx context.Context, store *refusingStore) error {
	engine := *r.rewinds
	store.Rewind = r.rewinds.rewindStore
	engine.rewindStore = store
	engine.prompt = &promptstate.MutexRegistry{}
	engine.sourceRewinds = &sourcerewind.Service{
		Planner: r.rewinds.sourceRewinds.Planner, Mutations: r.rewinds.sourceRewinds.Mutations, Documents: callerDocuments{},
	}
	_, err := engine.RewindToPrompt(ctx, r.Operation, r.SessionID, r.Anchor, r.Digest)
	return err
}

func (r *rewindRun) row() *sessionstore.RewindOperation {
	r.t.Helper()
	row, err := r.rewinds.rewindStore.GetRewindOperation(r.ctx, r.Operation)
	testutil.FailErr(r.t, "read rewind row", err)
	return row
}

// foundRewind is what a person finds: the project's files, the chat, and whether the turn can be
// rewound.
type foundRewind struct {
	files      string
	messages   int
	rewindable bool
}

var (
	beforeRewind = foundRewind{files: "created.txt=new edited.txt=after new-name.txt=moved", messages: 1, rewindable: true}
	rewound      = foundRewind{files: "edited.txt=before old-name.txt=moved"}
)

func (r *rewindRun) found() foundRewind {
	r.t.Helper()
	entries, err := os.ReadDir(r.root)
	testutil.FailErr(r.t, "list project", err)
	var files []string
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(r.root, entry.Name()))
		testutil.FailErr(r.t, "read project file", err)
		files = append(files, entry.Name()+"="+string(raw))
	}
	kept, err := r.rewinds.transcriptStore.GetMessages(r.ctx, r.SessionID)
	testutil.FailErr(r.t, "read chat", err)
	preview, err := r.rewinds.PreviewRewind(r.ctx, r.SessionID, r.Anchor)
	return foundRewind{files: strings.Join(files, " "), messages: len(kept), rewindable: err == nil && len(preview.Issues) == 0}
}

// A rewind whose commit could not be confirmed is finished by the next request for it, without a
// restart: its files are written and only the chat was left.
func TestRepeatedRewindFinishesTheOneLeftOpen(t *testing.T) {
	refused := errors.New("the database refused the call")
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed %t", committed), func(t *testing.T) {
			run := newRewindRun(t)
			err := run.execute(run.ctx, &refusingStore{read: refused, commit: func(commit func() (int, error)) (int, error) {
				if committed {
					_, err := commit()
					return 0, errors.Join(refused, err)
				}
				return 0, refused
			}})
			if !errors.Is(err, refused) {
				t.Fatalf("unconfirmed rewind returned %v, want the refused call", err)
			}
			result, err := run.rewinds.RewindToPrompt(run.ctx, run.Operation, run.SessionID, run.Anchor, run.Digest)
			testutil.FailErr(t, "repeat rewind", err)
			if got, want := slices.Sorted(slices.Values(result.RestoredPaths)), changedPaths(); !slices.Equal(got, want) {
				t.Errorf("repeated rewind restored %v, want %v", got, want)
			}
			if got := run.found(); got != rewound {
				t.Errorf("found %+v, want %+v", got, rewound)
			}
			if row := run.row(); row.Status != sessionstore.RewindCommitted {
				t.Errorf("row is %s, want committed", row.Status)
			}
		})
	}
}
