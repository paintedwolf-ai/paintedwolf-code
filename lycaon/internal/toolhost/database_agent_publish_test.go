package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/prompts"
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
			before := "package src\nfunc Old() {}\nfunc Run() { Old() }\n"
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
			// PersonDatabaseReviews must NOT attach an agent publisher.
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

			// Verify PublishAgentDatabaseChanges preserves MutationRecorder and writes through SourceMutations.
			offset1 := strings.Index(before, "Old")
			offset2 := strings.LastIndex(before, "Old")
			digest := textfile.SHA256([]byte(before))
			preview := relation.Preview{
				Digest: digest,
				Hunks: []relation.Hunk{
					{Path: name, Start: offset1, End: offset1 + 3, Original: "Old", Replacement: "New", Digest: digest},
					{Path: name, Start: offset2, End: offset2 + 3, Original: "Old", Replacement: "New", Digest: digest},
				},
			}
			bases, err := revisions.DatabaseBases(ctx, tc, entry, preview)
			testutil.FailErr(t, "bases", err)
			pub := revisions.PublishAgentDatabaseChanges(tc, entry, route)
			var recordedIDs []string
			n, unc, err := pub(ctx, relation.Intent{OperationID: tc.Identity.ToolCallID, RootID: entry.Key}, preview, bases, func(ids []string) error {
				recordedIDs = append(recordedIDs, ids...)
				return nil
			})
			testutil.FailErr(t, "agent publish", err)
			if n != 1 || unc || len(recordedIDs) != 1 {
				t.Fatalf("agent publish n=%d unc=%v ids=%v", n, unc, recordedIDs)
			}
			if !slices.Contains(spy.paths, name) {
				t.Fatalf("MutationRecorder lost path %q: recorded=%v", name, spy.paths)
			}
			after, err := os.ReadFile(path)
			testutil.FailErr(t, "read updated file", err)
			if !strings.Contains(string(after), "func New()") || !strings.Contains(string(after), "New()") {
				t.Fatalf("file not updated: %q", after)
			}

			// Verify unauthorized AskMode / ReadOnly actor is refused at publish time.
			tcDenied := tc
			tcDenied.Source.ReadOnly = true
			if _, _, err := revisions.PublishAgentDatabaseChanges(tcDenied, entry, route)(ctx, relation.Intent{OperationID: "denied", RootID: entry.Key}, preview, bases, func([]string) error { return nil }); err == nil {
				t.Fatalf("%s read-only agent publish must be refused", route)
			}
		})
	}
}
