package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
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
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
	writableCtx        context.Context
	readOnlyCtx        context.Context
	latest             tools.ToolContext
	// peer is the parent of the second folder.
	peer string
	// recordsFault is why the chat's records cannot be bound, if they cannot.
	recordsFault error
}

// setMode switches the session mode and the profile's command effects with it.
func (n *namespaceFixture) setMode(t *testing.T, mode api.SessionMode) {
	t.Helper()
	sess, err := n.sessions.SetMode(t.Context(), n.f.Session, mode)
	testutil.FailErr(t, "mode", err)
	n.sess = sess
	if mode == api.SessionModeAsk {
		n.setProfile(n.readOnly)
		n.ctx = n.readOnlyCtx
	} else {
		n.setProfile(n.writable)
		n.ctx = n.writableCtx
	}
}

func newNamespaceFixture(t *testing.T) *namespaceFixture {
	t.Helper()
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	n := &namespaceFixture{}
	home2 := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "django", f.Dir)
	n.peer = filepath.Join(t.TempDir(), "outer")
	peer := filepath.Join(n.peer, "peer")
	testutil.FailErr(t, "second folder", os.MkdirAll(peer, 0o700))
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
		tc.Host.Databases, tc.Host.DatabaseFault = live.Host.Databases, live.Host.DatabaseFault
		if n.recordsFault != nil {
			tc.Host.BindRecords = func(context.Context, *tools.ToolContext) error { return n.recordsFault }
		}
		tc.Turn.TurnOfferedToolNames = []string{"command", "python"}
		tc.Turn.TurnOfferedToolBindings = map[string]string{"command": "", "python": ""}
		n.latest = *tc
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
	// Vary tee independently of RedirectPublication so ordinary save cannot
	// accidentally agree with a synthetic tee gate.
	writablePrograms := toolreach.NewProgramTable(
		map[string]bool{"sqlite3": true},
		map[string]map[string]bool{"sqlite3": {"query": true, "session": true}},
	).WithRedirectPublication(true)
	readOnlyPrograms := toolreach.NewProgramTable(
		map[string]bool{"sqlite3": true, "tee": true},
		map[string]map[string]bool{"sqlite3": {"query": true}, "tee": {"each-target": true}},
	).WithRedirectPublication(false)
	writableCtx := sandbox.WithSessionID(toolreach.WithRequest(ctx, promptstest.StockToolReach(t, "command", "python").WithProgramTable(writablePrograms)), f.Session)
	readOnlyCtx := sandbox.WithSessionID(toolreach.WithRequest(ctx, promptstest.StockToolReach(t, "command", "python").WithProgramTable(readOnlyPrograms)), f.Session)

	n.f, n.ctx, n.writableCtx, n.readOnlyCtx, n.sessions, n.registry, n.folders = f, writableCtx, writableCtx, readOnlyCtx, session, registry, folders
	n.setProfile, n.writable, n.readOnly = setProfile, writable, readOnly
	setProfile(writable)
	return n
}

// namespaceCodes are the refusals whose recovery the live resolver supplies.
var namespaceCodes = []string{policycode.CommandDatabaseOperandProtected.String(), policycode.CommandDatabaseNameUnknown.String(), policycode.CommandDatabasePrivatePath.String(), policycode.PythonDatabaseProtected.String()}

// observeNamespaceSteps records the next steps each namespace refusal resolved.
func observeNamespaceSteps(t *testing.T) *[]oar.ResolvedSteps {
	t.Helper()
	observed := new([]oar.ResolvedSteps)
	oar.ActiveNextStepObservers.Store(t.Name(), oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
		if slices.Contains(namespaceCodes, r.ID) {
			*observed = append(*observed, steps)
		}
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(t.Name()) })
	return observed
}

// An ordinary file operation on the database namespace is refused with the
// code its structured target selects, exactly one access kind, and recovery
// whose every offered call runs in the same session. The refusal and its
// recovery depend on the operation, never on the session mode.
func TestDatabaseNamespaceRedirectsFromRealProducers(t *testing.T) {
	n := newNamespaceFixture(t)
	f := n.f
	steps := observeNamespaceSteps(t)
	visible := workspace.QuotedOperand("db", "django.db")
	private, err := n.folders.DatabasePath("abcdefghij")
	testutil.FailErr(t, "private directory", err)
	cases := []struct {
		script, code string
		access       projectpaths.DatabaseAccess
	}{
		{`cat "$db/django.db"`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseRawRead},
		{`od -c "$db/django.db"`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseRawRead},
		{`wc -l "$db/django.db"`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseRawRead},
		{`cp "$db/django.db" copy.db`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseCopy},
		{`tar -cf a.tar "$db/django.db"`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseCopy},
		{`rm "$db/django.db"`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseWrite},
		{`ls -l "$db"`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseMetadata},
		{`realpath "$db/django.db"`, policycode.CommandDatabaseOperandProtected.String(), projectpaths.DatabaseResolve},
		{`cat "$db/djnago.db"`, policycode.CommandDatabaseNameUnknown.String(), ""},
		{`sqlite3 "$db/djnago.db" .tables`, policycode.CommandDatabaseNameUnknown.String(), ""},
		{`cat ` + toolreach.QuoteProgram([]string{filepath.Join(private, "x.sqlite")}), policycode.CommandDatabasePrivatePath.String(), ""},
	}
	type outcome struct {
		code   string
		access projectpaths.DatabaseAccess
		calls  []string
	}
	results := map[api.SessionMode][]outcome{}
	for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
		n.setMode(t, mode)
		for _, tc := range cases {
			*steps = nil
			raw, err := f.Call(t, n.ctx, tc.script)
			testutil.FailErr(t, tc.script, err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != tc.code || out.CompletedEffects != 0 || out.Refusal.DeliveryFailure != nil || out.Refusal.Feedback == "" {
				t.Fatalf("%s %s: outcome=%+v refusal=%+v", mode, tc.script, out, out.Refusal)
			}
			got := outcome{code: out.Refusal.Code}
			for _, access := range []projectpaths.DatabaseAccess{projectpaths.DatabaseRawRead, projectpaths.DatabaseCopy, projectpaths.DatabaseWrite, projectpaths.DatabaseMetadata, projectpaths.DatabaseResolve, projectpaths.DatabaseLaunch} {
				if out.Refusal.Details[string(access)] == true {
					if got.access != "" {
						t.Fatalf("%s: two access kinds %v", tc.script, out.Refusal.Details)
					}
					got.access = access
				}
			}
			if got.access != tc.access {
				t.Fatalf("%s %s: access %q, want %q", mode, tc.script, got.access, tc.access)
			}
			// Only visible names are listed, and none the session cannot open.
			if !strings.Contains(out.Refusal.Feedback, visible) || strings.Contains(out.Refusal.Feedback, "x.sqlite") {
				t.Fatalf("%s %s: listing %q", mode, tc.script, out.Refusal.Feedback)
			}
			if len(*steps) != 1 || (*steps)[0].Err != nil {
				t.Fatalf("%s %s: steps %+v", mode, tc.script, *steps)
			}
			for _, call := range (*steps)[0].Calls {
				if call.Partial {
					t.Fatalf("%s %s: partial call %+v", mode, tc.script, call)
				}
				got.calls = append(got.calls, n.runOffered(t, call))
			}
			if tc.code == policycode.CommandDatabaseOperandProtected.String() && len(got.calls) == 0 {
				t.Fatalf("%s %s: no inspection offered", mode, tc.script)
			}
			// Verify the live recovery resolver and frozen RedirectPublication
			// authority match whether executing `>` into $scratch actually
			// succeeds in this mode (with tee varied inversely).
			if tc.access == projectpaths.DatabaseCopy {
				wantSave := mode == api.SessionModeAgent
				facts, ok := projectpaths.DatabaseRecovery(n.latest, f.Boundary, nil, "")(n.ctx, n.latest.Identity.SessionID, n.latest.ProfileID())
				deliveredSave := ok && facts.Save && toolreach.FromContext(n.ctx).RedirectPublication()
				if !ok || deliveredSave != wantSave {
					t.Fatalf("%s %s: deliveredSave=%v (facts.Save=%v redirectPub=%v) ok=%v, want %v", mode, tc.script, deliveredSave, facts.Save, toolreach.FromContext(n.ctx).RedirectPublication(), ok, wantSave)
				}
				saveRaw, saveErr := f.Call(t, n.ctx, `sqlite3 -readonly "$db/django.db" .tables > "$scratch/tables.txt"`)
				var saveOut command.ProgramOutcome
				if saveErr == nil {
					testutil.FailErr(t, "decode save redirect", json.Unmarshal([]byte(saveRaw), &saveOut))
				}
				saved := saveErr == nil && saveOut.Status == 0 && saveOut.Refusal == nil
				if saved != wantSave {
					t.Fatalf("%s %s: redirect to scratch succeeded=%v, want %v (err=%v out=%+v)", mode, tc.script, saved, wantSave, saveErr, saveOut)
				}
			}
			results[mode] = append(results[mode], got)
		}
	}
	// External launches are refused in Agent mode with database_launch (Ask
	// mode blocks external launch before operand inspection).
	n.setMode(t, api.SessionModeAgent)
	*steps = nil
	raw, err := f.Call(t, n.ctx, `external sh "$db/django.db"`)
	testutil.FailErr(t, "external launch", err)
	var launchOut command.ProgramOutcome
	testutil.FailErr(t, "decode launch", json.Unmarshal([]byte(raw), &launchOut))
	if launchOut.Refusal == nil || launchOut.Refusal.Code != policycode.CommandDatabaseOperandProtected.String() || launchOut.Refusal.Details[string(projectpaths.DatabaseLaunch)] != true || launchOut.CompletedEffects != 0 || launchOut.Refusal.DeliveryFailure != nil {
		t.Fatalf("external launch: outcome=%+v refusal=%+v", launchOut, launchOut.Refusal)
	}
	if len(*steps) != 1 || (*steps)[0].Err != nil || len((*steps)[0].Calls) == 0 {
		t.Fatalf("external launch: steps %+v", *steps)
	}
	for _, call := range (*steps)[0].Calls {
		n.runOffered(t, call)
	}
	for i := range cases {
		agent, ask := results[api.SessionModeAgent][i], results[api.SessionModeAsk][i]
		if agent.code != ask.code || agent.access != ask.access || !slices.Equal(agent.calls, ask.calls) {
			t.Fatalf("%s: Agent %+v, Ask %+v", cases[i].script, agent, ask)
		}
	}
}

// runOffered executes one offered call in the fixture's session and requires
// it to succeed without changing anything. It returns the call's identity.
func (n *namespaceFixture) runOffered(t *testing.T, call toolreach.Call) string {
	t.Helper()
	switch call.Tool {
	case "python":
		help, err := n.invokePython(t, call.Args)
		if err != nil || help.ExitCode != 0 || help.Stop != nil || help.Stdout == "" {
			t.Fatalf("offered %+v failed %+v %v", call, help, err)
		}
		return fmt.Sprint("python ", call.Args)
	case "command":
		script, _ := call.Args["command"].(string)
		result := callComposedProgram(t, n.f, script)
		if script == "" || result.Status != 0 || result.CompletedEffects != 0 || result.Refusal != nil {
			t.Fatalf("offered %q failed %+v", script, result)
		}
		return script
	}
	t.Fatalf("unexpected call %+v", call)
	return ""
}

func (n *namespaceFixture) invokePython(t *testing.T, args map[string]any) (portablepython.ToolResponse, error) {
	t.Helper()
	raw, err := n.f.Invoke(t, n.ctx, "python", args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return n.f.Runtime.Executor.Invoke(ctx, "python", args, tc)
	})
	var out portablepython.ToolResponse
	if raw != "" {
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
	}
	return out, err
}

// Python lists the namespace as the command does, names resolve the same
// way, and any other file operation on it ends the run with one typed stop in
// every mode. Guest exceptions carry the host's code, never a kind word.
func TestDatabaseNamespaceInPortablePython(t *testing.T) {
	n := newNamespaceFixture(t)
	f := n.f
	steps := observeNamespaceSteps(t)
	listing := callComposedProgram(t, f, `ls "$db"`)
	if listing.Status != 0 || listing.Stdout == "" {
		t.Fatalf("command listing %+v", listing)
	}
	want := strings.Fields(listing.Stdout)
	run := func(code string) (portablepython.ToolResponse, error) {
		t.Helper()
		*steps = nil
		return n.invokePython(t, map[string]any{"code": code})
	}
	for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
		n.setMode(t, mode)
		listed, err := run("import os, glob\nprint(\" \".join(sorted(os.listdir(os.environ[\"db\"]))))\nprint(\" \".join(sorted(os.path.basename(p) for p in glob.glob(os.environ[\"db\"] + \"/*.db\"))))\n")
		testutil.FailErr(t, "list", err)
		lines := strings.Split(strings.TrimSpace(listed.Stdout), "\n")
		if listed.ExitCode != 0 || len(lines) != 2 || !slices.Equal(strings.Fields(lines[0]), want) || !slices.Equal(strings.Fields(lines[1]), want) {
			t.Fatalf("%s: python listing %q, command %q stderr=%q", mode, listed.Stdout, want, listed.Stderr)
		}
		unknown, err := run("import sqlite3\ntry:\n    sqlite3.connect(\"$db/djnago.db\")\nexcept sqlite3.DatabaseError as e:\n    print(e)\n")
		testutil.FailErr(t, "unknown", err)
		if _, text := databaseGuestRefusal(shell.ErrUnknownName); unknown.Workspace.Refused != 1 || strings.TrimSpace(unknown.Stdout) != text {
			t.Fatalf("%s: guest refusal %q refused=%d want %q", mode, unknown.Stdout, unknown.Workspace.Refused, text)
		}
		for _, attempt := range []string{
			"open(os.environ[\"db\"] + \"/django.db\", \"rb\").read(16)",
			"import shutil; shutil.copy(os.environ[\"db\"] + \"/django.db\", \"copy.db\")",
			"os.unlink(os.environ[\"db\"] + \"/django.db\")",
		} {
			out, err := run("import os\n" + attempt + "\n")
			refusal, refused := guidance.RefusalFromError(err)
			if out.Stop == nil || out.Stop.Code != policycode.PythonDatabaseProtected || refused && refusal.Code() != policycode.PythonDatabaseProtected {
				t.Fatalf("%s %s: stop=%+v err=%v", mode, attempt, out.Stop, err)
			}
			if len(*steps) != 1 || (*steps)[0].Err != nil || len((*steps)[0].Calls) == 0 {
				t.Fatalf("%s %s: steps %+v", mode, attempt, *steps)
			}
			for _, call := range (*steps)[0].Calls {
				n.runOffered(t, call)
			}
		}
	}
}
