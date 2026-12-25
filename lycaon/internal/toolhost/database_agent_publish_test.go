package toolhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type spyMutationRecorder struct {
	paths []string
}

func (s *spyMutationRecorder) RecordPrimaryMutation(_ context.Context, _, _, relPath string) {
	s.paths = append(s.paths, relPath)
}

func TestAgentDatabasePublishPreservesAdmissionAndMutationRecording(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	ctx := t.Context()

	f := newComposedProgramFixture(t)
	home := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "root", f.Dir)
	_, err := f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE project_id=? AND kind!='outside'", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "assign project variables", err)
	_, err = f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name='abcdefghij' WHERE id=?", f.Session)
	testutil.FailErr(t, "folder assignment", err)

	store := sessionstore.NewSQL(f.Database).Sessions
	sess, err := store.SetMode(ctx, f.Session, api.SessionModeAgent)
	testutil.FailErr(t, "agent mode", err)
	registry := project.NewSQLRegistry(f.Database)
	service := sessionscope.New(store)
	service.SetProjects(registry)
	folders := scratch.New(home)
	folders.BindNames(store)
	testutil.FailErr(t, "bind databases", service.BindDatabases(ctx, folders, f.Boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close databases", service.CloseDatabases()) })

	life := new(execution.Lifetime)
	life.SetScratch(folders)
	tcService := toolcontext.New(store, nil, service, limits.New(settings.SessionLimits{}, service), profiles.New(store, nil, service), nil, life)
	tcService.SetProjects(registry)

	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(f.Database, ledger)
	defer mutations.Close()

	memLimits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	memory, err := toolcontract.NewProgramMemory(memLimits)
	testutil.FailErr(t, "memory", err)
	revisions := native.ExecutionRevisions{Boundary: f.Boundary, Memory: memory}

	for _, route := range []string{"command", "python"} {
		t.Run(route, func(t *testing.T) {
			name := "agent_" + route + ".go"
			oldSym := "Old_" + route
			newSym := "New_" + route
			runSym := "Run_" + route
			before := "package src\nfunc " + oldSym + "() {}\nfunc " + runSym + "() { " + oldSym + "() }\n"
			path := filepath.Join(f.Dir, name)
			testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(before), 0o600))

			tc, err := tcService.Build(ctx, sess, "fixture", inject.Machine{ProfileID: "fixture"})
			testutil.FailErr(t, "build tc", err)
			if tc.Host.Databases == nil {
				t.Fatal("missing Databases frame on fixture tool context")
			}
			tc.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
			tc.Identity.UserTurn = 1
			tc.Identity.ToolCallID = uuid.NewString()
			tc.Source.SourceLedger = ledger
			tc.Source.SourceMutations = mutations
			spy := &spyMutationRecorder{}
			tc.Source.MutationRecorder = spy

			var entry workspace.Entry
			for _, e := range tc.Host.Databases.Entries() {
				if e.RootID() == "root" {
					entry = e
				}
			}
			personRev, err := PersonDatabaseReviews(tc, entry, revisions)
			testutil.FailErr(t, "person reviews", err)
			if personRev.CanApply() {
				t.Fatal("PersonDatabaseReviews must not attach an unconditional agent publisher")
			}
			personRev.Close()

			broker, err := databaseBroker(ctx, tc, f.Boundary, nil, memory, tc.Host.Databases, sourceparse.New(), projectpaths.DatabaseBudget{Memory: memory}, "exec-"+route, true)
			testutil.FailErr(t, "broker", err)
			read := func(context.Context, string) (shell.Broker, error) { return broker, nil }
			rev, err := databaseReviews(tc, entry, read, revisions, true, route)
			testutil.FailErr(t, "databaseReviews", err)
			defer rev.Close()
			if !rev.CanApply() {
				t.Fatalf("databaseReviews(%s) should authorize agent apply", route)
			}

			// 1. Real route execution (sqlite3 shell.Run vs Python shell.OpenStaged) through databaseReviews:
			// default preview=0 applies through PublishAgentDatabaseChanges and preserves MutationRecorder.
			operand := filepath.Join(projectpaths.DatabaseDir(tc), entry.Name)
			renameSQL := "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'" + newSym + "' FROM definitions d CROSS JOIN snapshot s WHERE d.name='" + oldSym + "' AND d.path='" + name + "'"
			testutil.FailErr(t, "route default rename", execDatabaseRoute(ctx, route, operand, tc, rev, broker, f.Boundary, memory, "apply-"+route, renameSQL, nil))
			if !slices.Contains(spy.paths, name) {
				t.Fatalf("MutationRecorder lost path %q: recorded=%v", name, spy.paths)
			}
			after, err := os.ReadFile(path)
			testutil.FailErr(t, "read updated file", err)
			if !strings.Contains(string(after), "func "+newSym+"()") || !strings.Contains(string(after), newSym+"()") {
				t.Fatalf("file not updated on %s route: %q", route, after)
			}

			// 2. Mode parity (AskMode & ReadOnly): both routes refuse at execute with zero mutation.
			for _, denyMode := range []string{"ask", "readonly"} {
				tcDenied := tc
				if denyMode == "ask" {
					tcDenied.Source.AskMode = true
				} else {
					tcDenied.Source.ReadOnly = true
				}
				revDenied, err := databaseReviews(tcDenied, entry, read, revisions, false, route)
				testutil.FailErr(t, "denied reviews", err)
				if err := execDatabaseRoute(ctx, route, operand, tcDenied, revDenied, broker, f.Boundary, memory, "deny-"+denyMode+"-"+route, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Blocked_"+route+"' FROM definitions d CROSS JOIN snapshot s WHERE d.name='"+newSym+"' AND d.path='"+name+"'", nil); err == nil {
					t.Fatalf("%s route allowed %s request", route, denyMode)
				}
				revDenied.Close()
			}

			// 3. Exact-path / review denial (FileChangeReview refuses publication): both routes refuse with zero mutation.
			tcReviewDeny := tc
			tcReviewDeny.Files.FileChangeReview = func(context.Context, []tools.FileChange) error {
				return errors.New("exact path approval denied")
			}
			revReviewDeny, err := databaseReviews(tcReviewDeny, entry, read, revisions, true, route)
			testutil.FailErr(t, "review-deny reviews", err)
			if err := execDatabaseRoute(ctx, route, operand, tcReviewDeny, revReviewDeny, broker, f.Boundary, memory, "review-deny-"+route, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'BlockedReview_"+route+"' FROM definitions d CROSS JOIN snapshot s WHERE d.name='"+newSym+"' AND d.path='"+name+"'", nil); err == nil {
				t.Fatalf("%s route bypassed exact-path review denial", route)
			}
			revReviewDeny.Close()

			// 4. Changed authority before publication (mode switched to Ask between selection and commit): refused on both routes.
			if err := execDatabaseRoute(ctx, route, operand, tc, rev, broker, f.Boundary, memory, "revoked-"+route, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Revoked_"+route+"' FROM definitions d CROSS JOIN snapshot s WHERE d.name='"+newSym+"' AND d.path='"+name+"'", func() {
				_, _ = store.SetMode(ctx, f.Session, api.SessionModeAsk)
			}); err == nil {
				t.Fatalf("%s route published after session authority changed to Ask", route)
			}
			_, err = store.SetMode(ctx, f.Session, api.SessionModeAgent)
			testutil.FailErr(t, "restore agent mode", err)
			finalAfter, err := os.ReadFile(path)
			testutil.FailErr(t, "read final file", err)
			if string(finalAfter) != string(after) {
				t.Fatalf("%s denied/revoked paths mutated file: %q", route, finalAfter)
			}
		})
	}
}

func execDatabaseRoute(
	ctx context.Context,
	route, operand string,
	curTC tools.ToolContext,
	curRev *workspace.Reviews,
	curBroker shell.Broker,
	boundary *sandbox.Boundary,
	memory *toolcontract.ProgramMemory,
	opID, sqlText string,
	beforeCommit func(),
) error {
	origin := relation.Origin{SessionID: curTC.Identity.SessionID, Agent: curTC.Identity.Agent, Turn: curTC.Identity.UserTurn, ToolCallID: curTC.Identity.ToolCallID}
	admit := func(admitCtx context.Context, _ shell.Write) error {
		if !databaseWrites(admitCtx, boundary, curTC) {
			return workspace.ErrUnavailable
		}
		return nil
	}
	if route == "command" {
		if beforeCommit != nil {
			beforeCommit()
		}
		var out bytes.Buffer
		_, runErr := shell.Run(ctx, shell.Invocation{
			Args: []string{operand, sqlText}, Broker: curBroker, Budget: projectpaths.DatabaseBudget{Memory: memory},
			Origin: origin, OperationID: opID, Previews: curRev,
			AdmitWrite: admit,
			Stdout:     &out, Stderr: io.Discard,
		})
		return runErr
	}
	st, stErr := curBroker.(shell.Stager).Stage(ctx, operand)
	if stErr != nil {
		return stErr
	}
	defer func() { _ = st.Close() }()
	r, openErr := shell.OpenStaged(ctx, shell.Invocation{
		Args: []string{operand}, Broker: &routeStageBroker{Broker: curBroker, stage: st}, Budget: projectpaths.DatabaseBudget{Memory: memory},
		Origin: origin, OperationID: opID, Previews: curRev, AdmitWrite: admit,
	})
	if openErr != nil {
		return openErr
	}
	defer func() { _ = r.Close() }()
	if beforeCommit != nil {
		c0, e0 := r.Execute("BEGIN", shell.Parameters{})
		if c0 != nil {
			_ = c0.Close()
		}
		if e0 != nil {
			return e0
		}
		c1, e1 := r.Execute(sqlText, shell.Parameters{})
		if c1 != nil {
			_ = c1.Close()
		}
		if e1 != nil {
			return e1
		}
		beforeCommit()
		return r.Commit()
	}
	c, runErr := r.Execute(sqlText, shell.Parameters{})
	if c != nil {
		_ = c.Close()
	}
	return runErr
}

type routeStageBroker struct {
	shell.Broker
	stage shell.Staging
}

func (b *routeStageBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if !readonly {
		return b.stage.Lease(ctx)
	}
	return b.Broker.Open(ctx, operand, true)
}
