package app

import (
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The composed application answers which records a turn may read, for every
// shipped profile that runs commands, from the profile.
func TestRecordReachFollowsProfileInTheComposedApplication(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the production tool and session graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-record-reach")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build application", err)
	closeApp(t, app)
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, dir)
	sess, err := app.Sessions.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load shipped profiles", err)

	checked := 0
	for _, profile := range profiles {
		host, err := app.Sessions.Manager.ReaderFacts.HostFacts(t.Context(), sess, profile.ID)
		testutil.FailErr(t, "resolve reader facts for "+profile.ID, err)
		if host.RecordsUnreadable {
			t.Errorf("%s: a profile decision was reported as a failed read", profile.ID)
		}
		if !profile.ToolAllowed("command") {
			if host.RecordsDatabase != "" || host.FolderDatabase {
				t.Errorf("%s cannot run commands but was offered databases", profile.ID)
			}
			continue
		}
		checked++
		checkProfileRecordReach(t, app, sess, host, profile)
	}
	if checked == 0 {
		t.Fatal("no shipped profile runs commands")
	}
	testutil.FailErr(t, "close databases", app.Sessions.Manager.Workspace.CloseDatabases())
	host, err := app.Sessions.Manager.ReaderFacts.HostFacts(t.Context(), sess, toolcontract.CoordinatorProfileID)
	testutil.FailErr(t, "resolve reader facts without databases", err)
	if !host.RecordsUnreadable || host.RecordsDatabase != "" || host.FolderDatabase {
		t.Errorf("closed databases: unreadable %t, records %q, folders %t", host.RecordsUnreadable, host.RecordsDatabase, host.FolderDatabase)
	}
}

func checkProfileRecordReach(t *testing.T, app *ServeApp, sess *wire.Session, host prompts.HostFacts, profile sandbox.ToolProfile) {
	t.Helper()
	ctx := sandbox.WithSessionID(t.Context(), sess.ID)
	surface := ""
	if profile.ID == toolcontract.CoordinatorProfileID {
		surface = "implement_investigate"
	}
	table := app.Sessions.Manager.Coordinator.Guards.ProgramTable(ctx, profile.ID, surface)
	if table == nil {
		t.Fatalf("%s: no program table", profile.ID)
	}
	turn := toolreach.Offered([]string{toolreach.ProgramTool}).WithProgramTable(table)

	reader, err := prompts.NewReader(host, prompts.TurnProjection{ProfileID: profile.ID, SurfaceID: surface, Declared: true})
	testutil.FailErr(t, "build the profile's reader", err)

	granted := profile.Records
	if granted == nil {
		granted = slices.Sorted(maps.Keys(recordrelations.AllKinds()))
	}
	for _, kind := range []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind} {
		relation := map[recordrelations.Kind]recordrelations.Name{
			recordrelations.SessionKind: recordrelations.Messages, recordrelations.CoordinationKind: recordrelations.Workers,
		}[kind]
		want := false
		for _, held := range granted {
			want = want || held == kind
		}
		statement := []string{"sqlite3", "-readonly", host.RecordsDatabase, "SELECT * FROM " + string(relation)}
		if got := turn.RecordRelation(string(relation), "", nil); got != want {
			t.Errorf("%s: a step may name %s = %v, want %v", profile.ID, relation, got, want)
		}
		operand := ""
		if want {
			operand = host.RecordsDatabase
		}
		if got := turn.RecordsDatabase(relation); got != operand || want && got == "" {
			t.Errorf("%s: a notice addresses %s at %q, want %q", profile.ID, relation, got, operand)
		}
		fact := map[recordrelations.Kind]string{recordrelations.SessionKind: "session_records", recordrelations.CoordinationKind: "coordination_records"}[kind]
		if got := reader.Facts()[fact]; got != operand {
			t.Errorf("%s: a prompt addresses %s at %v, want %q", profile.ID, relation, got, operand)
		}
		if got := turn.ProgramInvocation(ctx, statement...); got != want {
			t.Errorf("%s: a step may run %q = %v, want %v", profile.ID, statement, got, want)
		}
	}
	secrets := profile.ToolAllowed("secret_generate")
	if got := turn.ProgramInvocation(ctx, "sqlite3", "-readonly", host.RecordsDatabase, "SELECT name FROM secrets"); got != secrets {
		t.Errorf("%s: a step may list secrets = %v, holds the secret tools = %v", profile.ID, got, secrets)
	}
	// A retired call comes back as a statement that runs where its operation is granted.
	for _, released := range []struct {
		tool, operation string
		args            map[string]any
	}{
		{"task", "workers.insert", map[string]any{
			"name": "w", "agent_type": "explore", "shared_context": "it's shared", "files": []any{"a.go"}, "after_workers": []any{"v"},
			"brief": map[string]any{"goal": "a", "done_when": []any{"b"}}, "scope": map[string]any{"mode": "read"},
		}},
		{"worker_cancel", "workers.stop", map[string]any{"worker": "w", "reason": "done"}},
	} {
		call, ok := recordrelations.StatementForCall(released.tool, released.args, nil)
		want := slices.Contains(profile.RecordWriteOperations, released.operation)
		if got := turn.ProgramInvocation(ctx, "sqlite3", `"$db/records.db"`, call.SQL); !ok || len(call.Unplaced) > 0 || got != want {
			t.Errorf("%s: may run %q = %v (without %v), want %v", profile.ID, call.SQL, got, call.Unplaced, want)
		}
	}
	// A retired read comes back as a query that runs where its rows are granted.
	folder := func(path string) (string, string, bool) { return `"$db/app.db"`, path, true }
	for _, args := range []map[string]any{
		{},
		{"path": "a.go", "limit": float64(5), "before_ordinal": float64(9)},
		{"mode": "mine"},
		{"mode": "version", "path": "a.go", "version_id": "v2"},
		{"mode": "lines", "path": "a.go", "start_line": float64(2), "end_line": float64(4)},
		{"mode": "diff", "path": "a.go"},
		{"mode": "diff", "path": "a.go", "version_id": "v2"},
		{"mode": "diff", "path": "a.go", "version_id": "v2", "base_version_id": "current"},
	} {
		call, ok := recordrelations.StatementForCall("source_history", args, folder)
		want := turn.RecordRelation(string(call.Relation), "root-1", nil)
		if got := turn.ProgramInvocation(ctx, "sqlite3", call.Database, call.SQL); !ok || len(call.Unplaced) > 0 || got != want {
			t.Errorf("%s: may run %q = %v (without %v), want %v", profile.ID, call.SQL, got, call.Unplaced, want)
		}
	}
	// One withheld relation withholds the whole statement.
	if (!turn.RecordRelation("messages", "", nil) || !turn.RecordRelation("workers", "", nil)) && turn.ProgramInvocation(ctx, "sqlite3", "-readonly", `"$db/records.db"`,
		"SELECT m.message_id FROM messages m JOIN workers w ON w.worker_id = m.worker_id") {
		t.Errorf("%s: a step joins a withheld relation", profile.ID)
	}
}
