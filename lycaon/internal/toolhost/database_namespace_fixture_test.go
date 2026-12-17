package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// namespaceFixture is a session with two attached roots, their managed
// databases, the staged Portable Python guest and the stock OAR plane, as a
// model reaches them through the command and python tools.
type namespaceFixture struct {
	f                  *programtest.Fixture
	ctx                context.Context
	sess               *api.Session
	sessions           sessionstore.SessionRepository
	registry           *project.SQLRegistry
	folders            *scratch.Folders
	setProfile         func(toolcontract.CommandEffects)
	writable, readOnly toolcontract.CommandEffects
}

// setMode switches the session mode and the profile's command effects with it.
func (n *namespaceFixture) setMode(t *testing.T, mode api.SessionMode) {
	t.Helper()
	sess, err := n.sessions.SetMode(t.Context(), n.f.Session, mode)
	testutil.FailErr(t, "mode", err)
	n.sess = sess
	if mode == api.SessionModeAsk {
		n.setProfile(n.readOnly)
	} else {
		n.setProfile(n.writable)
	}
}

func newNamespaceFixture(t *testing.T) *namespaceFixture {
	t.Helper()
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	t.Setenv(prompts.DatabaseTrialEnv, string(prompts.DatabaseWorked))
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	n := &namespaceFixture{}
	home2 := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "django", f.Dir)
	peer := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "peer", peer)
	_, err := f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE project_id=? AND kind!='outside'", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "assign project variables", err)
	_, err = f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name='abcdefghij' WHERE id=?", f.Session)
	testutil.FailErr(t, "folder assignment", err)
	session := sessionstore.NewSQL(f.Database).Sessions
	n.sess, err = session.SetMode(ctx, f.Session, api.SessionModeAgent)
	testutil.FailErr(t, "Agent mode", err)
	registry := project.NewSQLRegistry(f.Database)
	service := sessionscope.New(session)
	service.SetProjects(registry)
	folders := scratch.New(home2)
	folders.BindNames(session)
	testutil.FailErr(t, "install namespace", service.BindDatabases(ctx, folders, f.Boundary))
	t.Cleanup(func() { _ = service.CloseDatabases() })
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(f.Dir, "source.go"), []byte("package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"), 0600))
	testutil.FailErr(t, "ordinary sqlite", os.WriteFile(filepath.Join(f.Dir, "other.db"), nil, 0600))
	life := new(execution.Lifetime)
	life.SetScratch(folders)
	tcService := toolcontext.New(session, nil, service, limits.New(settings.SessionLimits{}, service), profiles.New(session, nil, service), nil, life)
	tcService.SetProjects(registry)
	f.Configure = func(tc *tools.ToolContext) {
		live, err := tcService.Build(ctx, n.sess, tc.ProfileID(), inject.Machine{ProfileID: tc.ProfileID()})
		testutil.FailErr(t, "tool context", err)
		tc.Source.Roots = live.Source.Roots
		tc.Source.ActiveRootID = live.Source.ActiveRootID
		tc.Source.AskMode = n.sess.Mode == api.SessionModeAsk
		tc.Source.ReadOnly = tc.Source.AskMode
		tc.Host.Databases = live.Host.Databases
		tc.Turn.TurnOfferedToolNames = []string{"command", "python"}
	}

	// Production stock OAR policy and renderer on the executor's rejection path.
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "load", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	pipeline.EnableAnchor(oar.AnchorToolPreInvoke)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)
	f.Runtime.Executor.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)})

	// Portable Python: the staged guest is required, never skipped.
	image, err := portablepython.DiscoverImageDir()
	testutil.FailErr(t, "discover staged portable Python image", err)
	py, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	t.Cleanup(func() { _ = py.Close(context.Background()) })
	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)
	service.BindDatabasePython(py.WorkspaceAvailable, tcService.DatabasePythonReady)
	f.Runtime.PortablePython = runner
	testutil.FailErr(t, "register python", f.Runtime.Registry.Register("python", runner.Run))

	writable := toolcontract.AllCommandEffects()
	readOnly, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	setProfile := func(effects toolcontract.CommandEffects) {
		profile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: effects}
		f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	}
	t.Cleanup(func() { f.Boundary.SetProfileSource(nil) })
	// The recipient sees the projected command and python schemas, as a
	// model does; recovery calls are offered only where a schema admits them.
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	reqCtx := sandbox.WithSessionID(toolreach.WithRequest(ctx, promptstest.StockToolReach(t, "command", "python").WithProgramTable(programs)), f.Session)

	n.f, n.ctx, n.sessions, n.registry, n.folders = f, reqCtx, session, registry, folders
	n.setProfile, n.writable, n.readOnly = setProfile, writable, readOnly
	setProfile(writable)
	return n
}
