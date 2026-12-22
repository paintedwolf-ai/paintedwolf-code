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
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Exercise the publication boundary directly: the reviewer saw both bases,
// but the second target may no longer match once the first is published.
func exerciseDatabaseJournal(t *testing.T, tc tools.ToolContext, owner native.ExecutionRevisions, entry workspace.Entry, dir string, revoke func(bool)) {
	t.Helper()
	for _, mode := range []string{"both", "second-edited", "revoked", "cancelled", "history-changed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			before := "package src\nvar Original = 1\n"
			after := strings.Replace(before, "Original", "Replacement", 1)
			changed := "package src\nvar Unrelated = 1\n"
			var preview relation.Preview
			for _, base := range []string{"first", "second"} {
				name := base + "_" + strings.ReplaceAll(mode, "-", "_") + ".go"
				path := filepath.Join(dir, name)
				testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(before), 0600))
				offset := strings.Index(before, "Original")
				preview.Hunks = append(preview.Hunks, relation.Hunk{Path: name, Start: offset, End: offset + len("Original"), Original: "Original", Replacement: "Replacement", Digest: textfile.SHA256([]byte(before))})
			}
			tc.Identity.ToolCallID = uuid.NewString()
			tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
				for _, c := range changes {
					if c.Preview.Before != before || c.Preview.After != after {
						return workspace.ErrStale
					}
				}
				return nil
			}
			bases, err := owner.DatabaseBases(ctx, tc, entry, preview)
			testutil.FailErr(t, "versions", err)
			changes, done, err := owner.DatabaseChanges(ctx, tc, entry, preview, bases)
			testutil.FailErr(t, "preview", err)
			defer done()
			if len(changes) != 2 || tc.ReviewFileChanges(ctx, changes...) != nil {
				t.Fatal("missing grouped diff")
			}
			op := relation.Intent{OperationID: tc.Identity.ToolCallID, RootID: entry.Key}
			var ids []string
			publishCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if mode == "revoked" {
				defer revoke(false)
			}
			var held, released bool
			enter := func(root string, paths []string) (func(), bool) {
				if root != dir || len(paths) != len(preview.Hunks) || paths[0] != preview.Hunks[0].Path || paths[1] != preview.Hunks[1].Path {
					t.Fatal("wrong checkpoint targets")
				}
				if mode == "history-changed" {
					return nil, false
				}
				held = true
				return func() { held = false; released = true }, true
			}
			n, unknown, err := owner.PublishDatabaseChanges(tc, entry, enter)(publishCtx, op, preview, bases, func(prepared []string) error {
				if !held {
					t.Fatal("prepared outside session gate")
				}
				ids = append(ids, prepared...)
				switch mode {
				case "cancelled":
					cancel()
				case "revoked":
					revoke(true)
				case "second-edited":
					return os.WriteFile(changes[1].Path, []byte(changed), 0600)
				}
				return nil
			})
			want := map[string]int{"both": 2, "second-edited": 1}[mode]
			if mode == "history-changed" {
				if len(ids) != 0 || released {
					t.Fatal("rewound history prepared for publication")
				}
			} else if len(ids) != 2 || ids[0] == ids[1] || !released || held {
				t.Fatal("incomplete session gate")
			}
			if n != want || unknown || (err == nil) != (want == 2) {
				t.Fatalf("publication applied %d, expected %d, uncertain=%v ids=%v error=%v", n, want, unknown, ids, err)
			}
			for i := range changes {
				data, err := os.ReadFile(changes[i].Path)
				testutil.FailErr(t, "actual source", err)
				expected := before
				if i < want {
					expected = after
				} else if i == 1 && mode == "second-edited" {
					expected = changed
				}
				if string(data) != expected {
					t.Fatalf("diverged target %d: %q", i, data)
				}
				if len(ids) == 0 {
					continue
				}
				applied, settled := native.ObserveReviewedPublication(tc, entry)(ctx, ids[i])
				if !settled || applied != (i < want) {
					t.Fatalf("journal mismatch at %d applied=%v settled=%v", i, applied, settled)
				}
			}
		})
	}
}

type spyMutationRecorder struct {
	paths []string
}

func (s *spyMutationRecorder) RecordPrimaryMutation(_ context.Context, _, _, relPath string) {
	s.paths = append(s.paths, relPath)
}

func TestAgentDatabasePublishPreservesAdmissionAndMutationRecording(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	t.Setenv(prompts.DatabaseTrialEnv, string(prompts.DatabaseWorked))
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
			personRev, err := PersonDatabaseReviews(ctx, tc, entry, revisions, "snap-1")
			testutil.FailErr(t, "person reviews", err)
			if personRev.CanApply() {
				t.Fatal("PersonDatabaseReviews must not attach an unconditional agent publisher")
			}
			personRev.Close()

			broker, err := databaseBroker(ctx, tc, f.Boundary, nil, memory, tc.Host.Databases, sourceparse.New(), projectpaths.DatabaseBudget{Memory: memory}, "exec-"+route, true)
			testutil.FailErr(t, "broker", err)
			rev, err := databaseReviews(tc, entry, broker, revisions, true, route)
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
				revDenied, err := databaseReviews(tcDenied, entry, broker, revisions, false, route)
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
			revReviewDeny, err := databaseReviews(tcReviewDeny, entry, broker, revisions, true, route)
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
