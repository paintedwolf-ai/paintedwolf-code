package app

import (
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
	t.Cleanup(func() { _ = app.Close() })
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

	// The prompt is told of the workers a SQL call of the same turn is told of.
	t.Run("workers", func(t *testing.T) {
		app.Sessions.Manager.ToolContext.SetWorkers(workerLedger{sess.ID: {{WorkerRecordID: "worker-1", ChildSessionID: "worker-session-1"}}})
		host, err := app.Sessions.Manager.ReaderFacts.HostFacts(t.Context(), sess)
		testutil.FailErr(t, "resolve reader facts", err)
		if want := map[string]string{"worker-1": "worker-session-1"}; !maps.Equal(host.RecordTopology.ChildWorkerSessions, want) {
			t.Errorf("the prompt knows workers %v, want %v", host.RecordTopology.ChildWorkerSessions, want)
		}
	})
}

// workerLedger lists the workers each session started.
type workerLedger map[string][]wire.WorkerTask

func (l workerLedger) ListBySession(_ context.Context, _, sessionID string, _ ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	return l[sessionID], nil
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
		granted = recordrelations.Kinds()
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
	// One withheld relation withholds the whole statement.
	if (!turn.RecordRelation("messages", "", nil) || !turn.RecordRelation("workers", "", nil)) && turn.ProgramInvocation(ctx, "sqlite3", "-readonly", `"$db/records.db"`,
		"SELECT m.message_id FROM messages m JOIN workers w ON w.worker_id = m.worker_id") {
		t.Errorf("%s: a step joins a withheld relation", profile.ID)
	}
}
