//go:build linux || darwin

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// reviewWorld is a chat with one folder, its database and its source history.
type reviewWorld struct {
	f         *databaseFixture
	ledger    string
	latest    *tools.ToolContext
	entry     workspace.Entry
	revisions native.ExecutionRevisions
	mutations *projectsource.SourceMutationService
}

func newReviewWorld(t *testing.T, source map[string]string) reviewWorld {
	t.Helper()
	w := reviewWorld{f: newComposedProgramFixture(t), latest: new(tools.ToolContext)}
	// Only write announces a change, so none arrives in the middle of a read.
	repochangetest.ControlStream(t, w.f.Dir, repochange.SettleQuiet)
	testdbseed.InsertProjectRootWithID(t, w.f.Database, testdbseed.DefaultProjectID, "r1", w.f.Dir)
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: w.f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	dir := filepath.Join(t.TempDir(), "private", "session")
	testutil.FailErr(t, "storage", os.MkdirAll(dir, 0o700))
	w.ledger = filepath.Join(dir, "bindings.sqlite")
	d := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close databases", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "bind", err)
	w.entry = frame.Entries()[0]
	w.f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = frame
		*w.latest = *tc
	}
	for name, text := range source {
		w.write(t, name, text)
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "memory", err)
	w.revisions = native.ExecutionRevisions{Boundary: w.f.Boundary, Memory: memory}
	ledger := sourceledger.New(w.f.Database, t.TempDir(), sourceledger.Timing{})
	w.mutations = projectsource.NewSourceMutationService(w.f.Database, ledger)
	t.Cleanup(func() { testutil.FailErr(t, "close source history", w.mutations.Close()) })
	return w
}

func (w reviewWorld) write(t *testing.T, name, text string) {
	t.Helper()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(w.f.Dir, name), []byte(text), 0o600))
	repochangetest.Touch(t, w.f.Dir)
}

func (w reviewWorld) run(t *testing.T, sql string) command.ProgramOutcome {
	t.Helper()
	return callComposedProgram(t, w.f, `sqlite3 "$db/root.db" "`+sql+`"`)
}

// saved tells whether a request is saved in a state.
func (w reviewWorld) saved(t *testing.T) func(workspace.ReviewState) bool {
	t.Helper()
	w.run(t, "CREATE TABLE kept(i)")
	db, err := sql.Open("sqlite", "file:"+w.ledger+"?mode=ro")
	testutil.FailErr(t, "open ledger", err)
	t.Cleanup(func() { testutil.FailErr(t, "close ledger", db.Close()) })
	return func(state workspace.ReviewState) bool {
		var count int
		err := db.QueryRowContext(context.WithoutCancel(t.Context()), "SELECT count(*) FROM reviews WHERE state=?", state).Scan(&count)
		return err == nil && count > 0
	}
}

func (w reviewWorld) execLedger(t *testing.T, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", w.ledger)
	testutil.FailErr(t, "open ledger", err)
	_, err = db.ExecContext(t.Context(), statement)
	testutil.FailErr(t, "change ledger", errors.Join(err, db.Close()))
}

// decide answers the one waiting proposal as the person would. Each step of
// the publication can be replaced to stand for what happens around it.
func (w reviewWorld) decide(t *testing.T, around func(workspace.Publish) workspace.Publish) (*workspace.Reviews, workspace.Review) {
	t.Helper()
	ctx := sandbox.WithSessionID(t.Context(), w.f.Session)
	tc := *w.latest
	tc.Source.SourceMutations = w.mutations
	tc.Identity.UserTurn = 1
	tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
	stored, err := tc.Host.Databases.Reviews(w.entry.Key, databaseCacheBudget(t), nil)
	testutil.FailErr(t, "stored proposals", err)
	items, err := stored.List(ctx)
	testutil.FailErr(t, "list", err)
	if len(items) != 1 || items[0].State != workspace.ReviewReady {
		t.Fatalf("proposals %+v", items)
	}
	reviews, err := toolhost.PersonDatabaseReviews(tc, w.entry, w.revisions)
	testutil.FailErr(t, "open the proposal", err)
	publish := w.revisions.PublishDatabaseChanges(tc, w.entry, func(string, []string) (func(), error) { return func() {}, nil })
	item := items[0]
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, true, around(publish))
		done <- err
	}()
	if err := <-done; err != nil && !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("decide: %v", err)
	}
	return reviews, item
}

const (
	renameRequest  = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'NEW',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='OLD'"
	reviewedSource = "package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"
	retargetCall   = "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id,preview) SELECT s.snapshot_id,c.site_id,c.callee_id,d.id,1 FROM calls c CROSS JOIN snapshot s CROSS JOIN definitions d WHERE d.name='Other'"
)

// renaming selects the definition by its name, as a request usually does.
func renaming(name, next string) func(*testing.T, reviewWorld) string {
	return asking(strings.NewReplacer("OLD", name, "NEW", next).Replace(renameRequest))
}

// renamingID names a definition that an earlier command returned. The gap in
// the source then reaches the proposal and not the selection.
func renamingID(name, next string) func(*testing.T, reviewWorld) string {
	return func(t *testing.T, w reviewWorld) string {
		t.Helper()
		found := w.run(t, "SELECT id FROM definitions WHERE name='"+name+"'")
		id := strings.TrimSpace(found.Stdout)
		if id == "" {
			t.Fatalf("no definition %s: %+v", name, found.Refusal)
		}
		return "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT snapshot_id,'" + id + "','" + next + "',1 FROM snapshot"
	}
}

// callingOften calls one function many times from one file.
func callingOften(times int) string {
	return "package src\nfunc Caller(){\n" + strings.Repeat("Callee()\n", times) + "}\nfunc Callee(){}\n"
}

func asking(request string) func(*testing.T, reviewWorld) string {
	return func(*testing.T, reviewWorld) string { return request }
}

// A person approves a rename while the chat asks for another name for the same
// definition. The first cannot be published now and goes back, and the newer
// one stays.
func TestNewerProposalOutlivesARefusedPublication(t *testing.T) {
	w := newReviewWorld(t, map[string]string{"source.go": reviewedSource})
	ctx := sandbox.WithSessionID(t.Context(), w.f.Session)
	profile, saved := w.f.defaultProfile, w.saved(t)
	begin, publishing, asked, answered := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	approve, prepare := sync.OnceFunc(func() { close(begin) }), sync.OnceFunc(func() { close(publishing) })
	var paused atomic.Bool
	w.f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		if saved(workspace.ReviewReady) && saved(workspace.ReviewPending) && paused.CompareAndSwap(false, true) {
			approve()
			<-publishing
		}
		return []sandbox.ToolProfile{profile}
	})
	var decided workspace.Review
	var failure error
	go func() {
		defer close(answered)
		defer prepare()
		<-begin
		tc := *w.latest
		tc.Source.SourceMutations = w.mutations
		tc.Identity.UserTurn = 1
		stored, err := tc.Host.Databases.Reviews(w.entry.Key, databaseCacheBudget(t), nil)
		if err != nil {
			failure = err
			return
		}
		items, err := stored.List(ctx)
		if err != nil || len(items) != 2 {
			failure = fmt.Errorf("proposals %+v: %w", items, err)
			return
		}
		first := items[1]
		reviews, err := toolhost.PersonDatabaseReviews(tc, w.entry, w.revisions)
		if err != nil {
			failure = err
			return
		}
		decided, failure = reviews.Decide(ctx, first.Intent.PlanID, first.Digest, true, func(context.Context, relation.Intent, relation.Preview, []string, func([]string) error) ([]workspace.FileResult, error) {
			prepare()
			<-asked
			return nil, workspace.ErrBusy
		})
	}()
	out := w.run(t, renaming("Callee", "First")(t, w)+";"+renaming("Callee", "Second")(t, w))
	close(asked)
	approve()
	<-answered
	if out.Status != 0 || !paused.Load() {
		t.Fatalf("requests %+v refusal=%+v", out, out.Refusal)
	}
	if failure != nil || decided.State != workspace.ReviewCanceled {
		t.Errorf("the person was answered %q, %v", decided.State, failure)
	}
	want := "canceled|\"Callee\" -> \"First\"\nready|\"Callee\" -> \"Second\"\n"
	if got := w.run(t, "SELECT p.state,h.preview FROM catalog.edit_plans p JOIN catalog.edit_hunks h ON h.plan_id=p.plan_id AND h.ordinal=1 ORDER BY p.state"); got.Stdout != want {
		t.Errorf("proposals %q refusal=%+v, want %q", got.Stdout, got.Refusal, want)
	}
}

func unchanged(p workspace.Publish) workspace.Publish { return p }

// reviewProducers holds what makes the host give each reason to a proposal.
// The reasons of a source file that stops being changeable after its proposal
// was made come from sourceAnswers.
var reviewProducers = map[relation.ReviewReason]struct {
	source  map[string]string
	request func(*testing.T, reviewWorld) string
	before  func(*testing.T, reviewWorld)
	after   func(*testing.T, reviewWorld)
	state   workspace.ReviewState
}{
	relation.ReasonStaleSnapshot: {
		request: asking("SELECT 1"), state: workspace.ReviewRefused,
		// The first command saves a request that it cannot hand over, and the
		// source changes before the next command does.
		before: func(t *testing.T, w reviewWorld) {
			w.run(t, "CREATE TABLE kept(i)")
			request := renaming("Callee", "Next")(t, w)
			w.execLedger(t, "CREATE TRIGGER refuse BEFORE INSERT ON reviews BEGIN SELECT RAISE(ABORT,'refused'); END")
			w.run(t, request)
			w.execLedger(t, "DROP TRIGGER refuse")
			w.write(t, "source.go", reviewedSource+"func Added(){}\n")
		},
	},
	relation.ReasonIncompleteInventory: {
		source:  map[string]string{"source.go": reviewedSource, "large.go": "package src\n//" + strings.Repeat("x", graph.MaxFileBytes) + "\n"},
		request: renamingID("Callee", "Next"), state: workspace.ReviewRefused,
	},
	relation.ReasonIncompleteSource: {
		source:  map[string]string{"source.go": reviewedSource + "func Open(){ elsewhere.Missing() }\n"},
		request: renaming("Callee", "Next"), state: workspace.ReviewRefused,
	},
	relation.ReasonUnsafeRename: {
		source:  map[string]string{"source.go": reviewedSource + "func Taken(){}\n"},
		request: renaming("Callee", "Taken"), state: workspace.ReviewRefused,
	},
	relation.ReasonUnsafeRetarget: {
		source:  map[string]string{"source.go": reviewedSource + "func Other(n int){}\n"},
		request: asking(retargetCall), state: workspace.ReviewRefused,
	},
	relation.ReasonResultTooLarge: {
		// The longer name makes the file larger than one command can analyze.
		source:  map[string]string{"source.go": callingOften(3000)},
		request: renaming("Callee", "N"+strings.Repeat("n", 250)), state: workspace.ReviewRefused,
	},
	relation.ReasonBindingChanged: {
		source:  map[string]string{"a.c": "static int old(int a, int b){ return a; }\nint run(int a, int b){ return old(a, b); }\n"},
		request: renaming("old", "offsetof"), state: workspace.ReviewRefused,
	},
	relation.ReasonIncompleteRecheck: {
		// The new name is a keyword, so the declaration no longer parses.
		source:  map[string]string{"a.c": "static int old(int a, int b){ return a; }\nint run(int a, int b){ return old(a, b); }\n"},
		request: renaming("old", "constexpr"), state: workspace.ReviewRefused,
	},
	relation.ReasonPreviewTooLarge: {
		source:  map[string]string{"source.go": callingOften(2600)},
		request: renaming("Callee", "N"+strings.Repeat("n", 130)), state: workspace.ReviewRefused,
	},
	relation.ReasonReviewsFull: {
		// Each change alone fits. The first one waits for the person.
		source:  map[string]string{"source.go": callingOften(2100), "second.go": strings.NewReplacer("Caller", "SecondCaller", "Callee", "Second").Replace(callingOften(2100))},
		request: renaming("Second", "Next"), state: workspace.ReviewRefused,
		before: func(t *testing.T, w reviewWorld) {
			if out := w.run(t, renaming("Callee", "First")(t, w)); out.Status != 0 {
				t.Fatalf("first change %+v refusal=%+v", out, out.Refusal)
			}
		},
	},
	relation.ReasonCannotValidateSource: {
		request: renaming("Callee", "Next"), state: workspace.ReviewFailed,
		// Another program edits the file after it was analyzed.
		before: func(t *testing.T, w reviewWorld) {
			drafts, configure, saved := &draftsBesideEdits{workspaceDrafts: newWorkspaceDrafts()}, w.f.Configure, w.saved(t)
			drafts.looked = func() {
				if saved(workspace.ReviewPending) {
					w.write(t, "source.go", reviewedSource+"func Added(){}\n")
				}
			}
			w.f.Configure = func(tc *tools.ToolContext) {
				configure(tc)
				tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
				tc.Source.EditorDocuments = drafts
			}
		},
	},
	relation.ReasonDestinationScope: {
		request: renaming("Callee", "Next"), state: workspace.ReviewRefused,
		before: func(_ *testing.T, w reviewWorld) {
			profile := w.f.defaultProfile
			profile.WriteGlobs = []string{"docs/**"}
			w.f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
		},
	},
	relation.ReasonDestinationReadOnly: {
		request: renaming("Callee", "Next"), state: workspace.ReviewRefused,
		before: func(t *testing.T, w reviewWorld) {
			testutil.FailErr(t, "protect source", os.Chmod(filepath.Join(w.f.Dir, "source.go"), 0o400))
		},
	},
	relation.ReasonSourceChanged: {
		request: renaming("Callee", "Next"), state: workspace.ReviewFailed,
		after: func(t *testing.T, w reviewWorld) {
			w.write(t, "source.go", reviewedSource+"func Added(){}\n")
			w.decide(t, unchanged)
		},
	},
	relation.ReasonNoPublication: {
		request: renaming("Callee", "Next"), state: workspace.ReviewFailed,
		// The host stops after the approval and before it changes a file.
		after: func(t *testing.T, w reviewWorld) {
			reviews, item := w.decide(t, func(workspace.Publish) workspace.Publish {
				return func(context.Context, relation.Intent, relation.Preview, []string, func([]string) error) ([]workspace.FileResult, error) {
					runtime.Goexit()
					return nil, nil
				}
			})
			w.reconcile(t, reviews, item)
		},
	},
	relation.ReasonInspectSourceLedger: {
		request: renaming("Callee", "Next"), state: workspace.ReviewUnconfirmed,
		// The host stops after it announced the change to the source history.
		after: func(t *testing.T, w reviewWorld) {
			reviews, item := w.decide(t, func(publish workspace.Publish) workspace.Publish {
				return func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]workspace.FileResult, error) {
					return publish(ctx, in, p, bases, func(ids []string) error {
						testutil.FailErr(t, "announce", prepared(ids))
						runtime.Goexit()
						return nil
					})
				}
			})
			w.reconcile(t, reviews, item)
		},
	},
}

// draftsBesideEdits calls looked whenever the host asks for one file's draft,
// which it does for each destination of a proposal.
type draftsBesideEdits struct {
	*workspaceDrafts
	looked func()
}

func (d *draftsBesideEdits) OpenDocument(ctx context.Context, project string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	d.looked()
	return d.workspaceDrafts.OpenDocument(ctx, project, branch, rootID, path)
}

func (w reviewWorld) reconcile(t *testing.T, reviews *workspace.Reviews, item workspace.Review) {
	t.Helper()
	tc := *w.latest
	tc.Source.SourceMutations = w.mutations
	_, err := reviews.Reconcile(sandbox.WithSessionID(t.Context(), w.f.Session), item.Intent.PlanID, item.Digest, native.ObserveReviewedPublication(tc, w.entry))
	testutil.FailErr(t, "reconcile", err)
}

// Another program edits the second file while the first is saved. The person
// learns which file was changed, and the chat can propose the rest.
func TestPartlySavedReviewNamesItsFiles(t *testing.T) {
	w := newReviewWorld(t, map[string]string{
		"caller.go": "package src\nfunc Caller(){ Callee() }\n",
		"source.go": "package src\nfunc Callee(){}\n",
	})
	if out := w.run(t, renaming("Callee", "Next")(t, w)); out.Status != 0 {
		t.Fatalf("request %+v refusal=%+v", out, out.Refusal)
	}
	reviews, _ := w.decide(t, func(publish workspace.Publish) workspace.Publish {
		return func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]workspace.FileResult, error) {
			return publish(ctx, in, p, bases, func(ids []string) error {
				if err := prepared(ids); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(w.f.Dir, "source.go"), []byte("package src\nfunc Callee(){ return }\n"), 0o600)
			})
		}
	})
	items, err := reviews.List(sandbox.WithSessionID(t.Context(), w.f.Session))
	testutil.FailErr(t, "list", err)
	want := []workspace.Outcome{{Path: "caller.go", Result: workspace.FileSaved}, {Path: "source.go", Result: workspace.FileNotSaved}}
	if len(items) != 1 || items[0].State != workspace.ReviewPartial || !slices.Equal(items[0].Outcomes(), want) || len(items[0].State.Actions()) != 0 {
		t.Fatalf("proposals %+v, want the outcomes %v", items, want)
	}
	repochangetest.Touch(t, w.f.Dir)
	w.f.ResetProfile()
	if out := w.run(t, renaming("Callee", "Next")(t, w)+"; SELECT state FROM catalog.edit_plans"); out.Status != 0 {
		t.Fatalf("second request %+v refusal=%+v", out, out.Refusal)
	}
}

// Each reason a proposal can carry comes out of the real request, proposal
// and publication path, and the model reads it from the plan.
func TestEveryDatabaseReviewReasonHasARealProducer(t *testing.T) {
	for _, reason := range relation.AllReviewReasonValues() {
		producer, ok := reviewProducers[reason]
		if !ok {
			if sourceAnswers[reason] == nil {
				t.Errorf("nothing makes the host give the reason %s", reason)
			}
			continue
		}
		t.Run(string(reason), func(t *testing.T) {
			source := producer.source
			if source == nil {
				source = map[string]string{"source.go": reviewedSource}
			}
			w := newReviewWorld(t, source)
			if producer.before != nil {
				producer.before(t, w)
			}
			if out := w.run(t, producer.request(t, w)); out.Status != 0 {
				t.Fatalf("request %+v refusal=%+v", out, out.Refusal)
			}
			if producer.after != nil {
				producer.after(t, w)
			}
			w.f.ResetProfile()
			want := string(producer.state) + "|" + string(reason) + "\n"
			if got := w.run(t, "SELECT state,reason FROM catalog.edit_plans WHERE state<>'ready'"); got.Stdout != want {
				t.Fatalf("plan %q refusal=%+v, want %q", got.Stdout, got.Refusal, want)
			}
		})
	}
}
