package database

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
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
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type databaseListingGate struct {
	hitl.ApprovalGate
	mu           sync.Mutex
	observations []listingReview
}

type listingReview struct {
	tool     string
	targets  []hitl.NativePathTarget
	decision api.ApprovalGate
	denied   bool
	operands int
}

func (g *databaseListingGate) Evaluate(ctx context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	result, err := g.ApprovalGate.Evaluate(ctx, action)
	g.mu.Lock()
	defer g.mu.Unlock()
	values, _ := action.Invocation.Args["operands"].([]any)
	g.observations = append(g.observations, listingReview{action.Invocation.Tool, action.Invocation.NativePathTargets, result.Gate(), result != nil && result.Denied, len(values)})
	return result, err
}

func (g *databaseListingGate) take() []listingReview {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.observations
	g.observations = nil
	return out
}

func TestDatabaseListingAuthority(t *testing.T) {
	f := newComposedProgramFixture(t)
	for _, operation := range []string{"list_dir", "stat"} {
		if _, exists := f.Host.Registry.Operation(operation); !exists {
			testutil.FailErr(t, "bind native catalog operation", f.Host.Registry.RegisterOperation(operation))
		}
	}
	ctx := t.Context()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "bundled approval rules", err)
	defer store.Close()
	gate := &databaseListingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{
		{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true, ReadOnly: true},
		{ID: "r2", Label: "peer", Variable: "peer", Authority: "two", Visible: true, ReadOnly: true},
	}}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	var launches atomic.Int32
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = frame
		tc.Source.AskMode = true
		tc.Source.RecordViewProcess = func(int) error { launches.Add(1); return nil }
	}
	const direct = `ls "$db"`
	const glob = `ls "$db"/*.db`
	check := func(script, operation, want string) {
		t.Helper()
		raw, err := f.Call(t, ctx, script)
		reviews := gate.take()
		t.Logf("program=%s reviews=%+v", script, reviews)
		testutil.FailErr(t, "run managed listing", err)
		var result command.ProgramOutcome
		testutil.FailErr(t, "receipt", json.Unmarshal([]byte(raw), &result))
		observed := false
		for _, review := range reviews {
			if review.tool == operation {
				observed = true
				if review.targets == nil || review.operands == 0 || len(review.targets) != 0 || review.decision != "" {
					t.Fatalf("virtual read reached physical gate %+v", review)
				}
			}
		}
		if !observed || result.Status != 0 || result.Stdout != want || result.CompletedEffects != 0 {
			t.Fatalf("listing %s got %+v", script, result)
		}
	}
	dir := filepath.VolumeName(f.ScratchDir) + filepath.FromSlash("/@db/")
	check(direct, "list_dir", "peer.db\nrecords.db\nroot.db\n")
	check(glob, "list_dir", dir+"peer.db\n"+dir+"records.db\n"+dir+"root.db\n")
	check(`stat -c '%s' "$db/root.db"`, "stat", "0\n")
	reg.Roots[1].Visible = false
	for _, script := range []string{direct, glob} {
		raw, err := f.Call(t, ctx, script)
		if script == direct {
			// Direct operands reach the literal owner. Visibility is checked
			// on read, after policy approval. Globs expand before dispatch.
			testutil.FailErr(t, "settle stale listing", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode stale listing", json.Unmarshal([]byte(raw), &out))
			if out.Status != 1 || out.Stdout != "" || out.Stderr != "" || len(out.NonzeroExecutions) != 1 ||
				!out.NonzeroExecutions[0].OwnerInvoked || out.NonzeroExecutions[0].OutputPublishable ||
				out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.NativeGaps != 0 {
				t.Fatalf("stale listing reached a different boundary: %+v", out)
			}
		} else {
			requireDatabasePathRefusal(t, script, raw, err, toolrejection.ToolOwnerFailedCode)
		}
		if launches.Load() != 0 {
			t.Fatal("listing launched a process")
		}
		gate.take()
	}
	frame, err = d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "renew after revocation", err)
	check(direct, "list_dir", "records.db\nroot.db\n")
	check(glob, "list_dir", dir+"records.db\n"+dir+"root.db\n")
	outside := t.TempDir()
	testutil.FailErr(t, "outside marker", os.WriteFile(filepath.Join(outside, "not-visible"), nil, 0600))
	raw, err := f.Call(t, ctx, direct+" '"+outside+"'")
	reviews := gate.take()
	t.Logf("mixed reviews=%+v", reviews)
	outsideGate := false
	for _, review := range reviews {
		if review.tool == "list_dir" && review.decision == api.GateOutsideRootsRead && len(review.targets) == 1 && review.targets[0].Path == outside && !review.targets[0].Write {
			outsideGate = true
		}
	}
	requireListingBlockedAtApproval(t, raw, err, isolation.CodeApprovalUnavailable)
	if !outsideGate || strings.Contains(raw, "not-visible") || launches.Load() != 0 {
		t.Fatalf("outside review=%+v launches=%d result=%s", reviews, launches.Load(), raw)
	}

	for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
		cfg := settings.ApprovalConfig{Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "list_dir", Effect: effect}}}
		testutil.FailErr(t, "set list policy", store.PutGlobal(cfg))
		raw, err = f.Call(t, ctx, glob)
		policy := false
		reviews = gate.take()
		for _, review := range reviews {
			if review.tool == "list_dir" && (effect == settings.ApprovalEffectAsk && review.decision != "" || effect == settings.ApprovalEffectDeny && review.denied) {
				policy = true
			}
		}
		if !policy || launches.Load() != 0 {
			t.Fatalf("missing %s %+v", effect, reviews)
		}
		want := isolation.CodeApprovalUnavailable
		if effect == settings.ApprovalEffectDeny {
			want = hitl.CodeApprovalRuleDenied
		}
		requireListingBlockedAtApproval(t, raw, err, want)
	}
}

// A real root may already own db. Its files retain ordinary policy even when
// a managed database has the same basename as a project file.
func TestDatabaseListingNamesake(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	if _, exists := f.Host.Registry.Operation("list_dir"); !exists {
		testutil.FailErr(t, "bind listing", f.Host.Registry.RegisterOperation("list_dir"))
	}
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "bundled rules", err)
	defer store.Close()
	gate := &databaseListingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{
		{ID: "r1", Label: "db", Variable: "db", Authority: "registered", Visible: true, ReadOnly: true},
		{ID: "hidden", Label: "hidden", Variable: "hidden", Authority: "hidden", ReadOnly: true},
	}}}
	d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private", "session"), nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "bind colliding root", err)
	if frame.Namespace() != "db_2" {
		t.Fatalf("unexpected namespace %s", frame.Namespace())
	}
	testutil.FailErr(t, "real file", os.WriteFile(filepath.Join(f.Dir, "db.db"), nil, 0600))
	testutil.FailErr(t, "project marker", os.WriteFile(filepath.Join(f.Dir, "marker"), nil, 0600))
	var launches atomic.Int32
	f.Configure = func(tc *tools.ToolContext) {
		tc.Source.RecordViewProcess = func(int) error { launches.Add(1); return nil }
		tc.Source.Roots[0].Variable = "db"
		tc.Source.Roots[0].Label = "db"
		tc.Host.Databases = frame
		tc.Source.AskMode = true
	}
	for _, probe := range []struct {
		script, want string
		physical     bool
	}{
		{`ls "$db"`, "db.db\nmarker\n", true},
		{`ls "$db_2"`, "db.db\nrecords.db\n", false},
		{`ls @db_2`, "db.db\nrecords.db\n", false},
	} {
		got := callComposedProgram(t, f, probe.script)
		if got.Status != 0 || got.Stdout != probe.want {
			t.Fatalf("%s: %+v", probe.script, got)
		}
		seen := false
		for _, r := range gate.take() {
			if r.tool != "list_dir" {
				continue
			}
			seen = true
			if r.targets == nil || (len(r.targets) > 0) != probe.physical {
				t.Fatalf("%s mixed namespace %+v", probe.script, r)
			}
		}
		if !seen {
			t.Fatalf("%s never reviewed", probe.script)
		}
	}
	for _, script := range []string{`ls "$db_2/hidden.db"`, `ls "$db_2/../db.db"`, `ls @db_2/./db.db`} {
		raw, err := f.Call(t, ctx, script)
		requireDatabasePathRefusal(t, script, raw, err, "COMMAND_OPERAND_INVALID")
		if launches.Load() != 0 {
			t.Fatal("listing launched a process")
		}
		for _, r := range gate.take() {
			if r.decision == api.GateOutsideRootsRead || len(r.targets) != 0 {
				t.Fatalf("invalid virtual name offered device access %+v", r)
			}
		}
	}
}

// A failed dispatch or a shell syntax error cannot prove confinement.
// Require a terminal command receipt and record where execution stopped.
func requireDatabasePathRefusal(t *testing.T, script, raw string, err error, expected string) {
	t.Helper()
	testutil.FailErr(t, "settle protected operand", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode protected operand", json.Unmarshal([]byte(raw), &out))
	if out.ProgramID == "" || out.Status == 0 || expected != out.StopCode || out.Stdout != "" || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.NativeGaps != 0 {
		t.Errorf("protected operand %s wanted %s, received status=%d stop=%s completed=%d uncertain=%d gaps=%d", script, expected, out.Status, out.StopCode, out.CompletedEffects, out.UncertainEffects, out.NativeGaps)
	}
	t.Logf("operand %s status=%d stop=%s children=%d", strings.Fields(script)[0], out.Status, out.StopCode, out.ExecutedChildren)
}

// Verify the policy decision (in the caller) and the
// absence of any invocation, publication, or completed operation.
func requireListingBlockedAtApproval(t *testing.T, raw string, err error, code string) {
	t.Helper()
	testutil.FailErr(t, "settle listing policy", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode listing policy", json.Unmarshal([]byte(raw), &out))
	if out.ProgramID == "" || out.Status == 0 || out.StopCode != code || out.Stdout != "" ||
		out.ExecutedChildren != 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.NativeGaps != 0 {
		t.Fatalf("unexpected policy receipt: %+v", out)
	}
	for _, execution := range out.NonzeroExecutions {
		if execution.OwnerInvoked || execution.OutputPublishable {
			t.Fatalf("approval let the owner run: %+v", execution)
		}
	}
}

// A physical target must not include virtual names even for operations
// whose owners defer opening paths until after policy and person review.
func TestDatabasePathReview(t *testing.T) {
	f := newComposedProgramFixture(t, "http_request")
	for _, name := range []string{"find", "grep", "read"} {
		if _, exists := f.Host.Registry.Operation(name); !exists {
			testutil.FailErr(t, "register "+name, f.Host.Registry.RegisterOperation(name))
		}
	}
	ctx := t.Context()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "rules", err)
	defer store.Close()
	gate := &databaseListingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	f.Host.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{
		{ID: "r", Label: "root", Variable: "root", Authority: "source", Visible: true},
	}}}
	d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private", "session"), nil)
	defer d.Close()
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "frame", err)
	testutil.FailErr(t, "host namesake", os.Mkdir(filepath.Join(f.Dir, "@db"), 0700))
	testutil.FailErr(t, "device source", os.WriteFile(filepath.Join(f.Dir, "@db", "root.db"), []byte("./@db/root.db\n"), 0600))
	var launches atomic.Int32
	for _, ask := range []bool{true, false} {
		f.Configure = func(tc *tools.ToolContext) {
			tc.Host.Databases = frame
			tc.Source.AskMode = ask
			tc.Source.RecordViewProcess = func(int) error { launches.Add(1); return nil }
		}
		// An explicit relative path addresses the ordinary project, even
		// when a pattern is identical to a registered virtual operand.
		out := callComposedProgram(t, f, `grep -F '@db/root.db' ./@db/root.db`)
		if out.Status != 0 || out.Stdout != "./@db/root.db\n" {
			t.Fatalf("ordinary namesake lost: %+v", out)
		}
		collision := callComposedProgram(t, f, `grep -F "${db_2}./@db/root.db" ./@db/root.db`)
		if collision.Status != 0 || collision.Stdout != out.Stdout {
			t.Fatalf("data expansion contaminated another path: %+v", collision)
		}
		for _, script := range []string{
			`p="${db_2}./@db/root.db"; p=./@db/root.db; cat "$p"`,
			`p=("${db_2}./@db/root.db" ./@db/root.db); cat "${p[1]}"`,
			`p=("${db_2}./@db/root.db" ./@db/root.db); p[0]=./@db/root.db; cat "${p[0]}"`,
			`p=("${db_2}./@db/root.db" ./@db/root.db); cat "${p[@]:1:1}"`,
			`p=("${db_2}ignored"); cat "${p[*]: -2}./@db/root.db"`,
			`p=("${db_2}ignored"); cat "${p[*]:0:0}./@db/root.db"`,
		} {
			read := callComposedProgram(t, f, script)
			if read.Status != 0 || read.Stdout != out.Stdout {
				t.Fatalf("independent ordinary scalar or array path %s: %+v", script, read)
			}
		}
		gate.take()
		// A visible entry is protected; an unset namespace variable or a
		// name outside the view is unknown.
		type pathProbe struct{ script, code string }
		protected, unknown := projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseNameUnknownCode
		probes := []pathProbe{
			{`p="${db_2}./@db/root.db"; cat "$p"`, unknown},
			{`p="${db_2}./@db"; p+=/root.db; cat "$p"`, unknown},
			{`p=("${db_2}./@db/root.db" ./@db/root.db); cat "${p[0]}"`, unknown},
			{`p=(./@db/root.db); p+=("${db_2}./@db/root.db"); cat "${p[@]}"`, unknown},
			{`p[4]="${db_2}./@db/root.db"; cat "${p[@]:0:1}"`, unknown},
			{`p[4]="${db_2}./@db/root.db"; other="${p[4]}"; cat "$other"`, unknown},
			{`find "$db/root.db" -type f -name "*.py" -print0 | xargs -0 grep -l "symbol" | head -n 200`, protected},
			{`find "$db" -type f`, protected}, {`find @db/no.db`, unknown}, {`find "$db"/*.db`, protected}, {`find "${db_2}./@db/"*.db`, unknown},
			{`grep -f "$db/root.db" source.go`, protected}, {`grep pattern @db/root.db`, protected},
			{`cat "$db/root.db"`, protected}, {`cd @db && find .`, protected}, {`find "$db_2/root.db"`, unknown},
			{`cat < "$db/root.db"`, protected}, {`cat < "$db_2/root.db"`, unknown},
			{`grep -F './@db/root.db' "${db_2}./@db/root.db"`, unknown},
			{`git -C "$db_2/root.db" status`, unknown}, {`git status -- "$db/root.db"`, protected},
			{`git status "$db/root.db"`, protected}, {`git ls-files "$db_2/root.db"`, unknown}, {`git blame @db/root.db`, protected},
			{`git grep symbol -- @db/root.db`, protected},
			{`source "$db_2/root.db"`, unknown}, {`source "$db/root.db"`, protected},
			{`sed -f "${db_2}./@db/root.db" source.go`, unknown},
		}
		if !ask {
			probes = append(probes, pathProbe{`printf data > "$db_2/root.db"`, unknown}, pathProbe{`printf data > "$db/root.db"`, protected},
				pathProbe{`patch -d "$db_2/root.db" -i update`, unknown}, pathProbe{`tar -cf archive.tar -C . @db/root.db`, protected},
				pathProbe{`external -- curl -T "$db_2/root.db" http://127.0.0.1:9/`, unknown},
				pathProbe{`external -- curl -T "$db/root.db" http://127.0.0.1:9/`, protected},
				pathProbe{`curl -T "$db_2/root.db" http://127.0.0.1:9/`, unknown}, pathProbe{`curl --data-binary "@$db/root.db" http://127.0.0.1:9/`, protected})
		}
		for _, probe := range probes {
			script := probe.script
			raw, err := f.Call(t, ctx, script)
			for _, r := range gate.take() {
				if len(r.targets) != 0 || r.decision != "" {
					t.Errorf("ask=%v %s reached policy %+v", ask, script, r)
				}
			}
			requireDatabasePathRefusal(t, script, raw, err, probe.code)
			if launches.Load() != 0 {
				t.Fatal("launch on managed operand")
			}
		}
	}
}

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
	runner := &portablePythonRunner{boundary: f.Boundary, approvalGate: settings.NewRuleApprovalGate(nil, settingstest.EmptySources())}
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
var namespaceCodes = []string{projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseNameUnknownCode, projectpaths.DatabasePrivatePathCode, string(pythonruntime.StopDatabaseProtected)}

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
		{`cat "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseRawRead},
		{`od -c "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseRawRead},
		{`wc -l "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseRawRead},
		{`cp "$db/django.db" copy.db`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseCopy},
		{`tar -cf a.tar "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseCopy},
		{`rm "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseWrite},
		{`ls -l "$db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseMetadata},
		{`realpath "$db/django.db"`, projectpaths.DatabaseOperandProtectedCode, projectpaths.DatabaseResolve},
		{`cat "$db/djnago.db"`, projectpaths.DatabaseNameUnknownCode, ""},
		{`sqlite3 "$db/djnago.db" .tables`, projectpaths.DatabaseNameUnknownCode, ""},
		{`cat ` + toolreach.QuoteProgram([]string{filepath.Join(private, "x.sqlite")}), projectpaths.DatabasePrivatePathCode, ""},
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
			if tc.code == projectpaths.DatabaseOperandProtectedCode && len(got.calls) == 0 {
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
	if launchOut.Refusal == nil || launchOut.Refusal.Code != projectpaths.DatabaseOperandProtectedCode || launchOut.Refusal.Details[string(projectpaths.DatabaseLaunch)] != true || launchOut.CompletedEffects != 0 || launchOut.Refusal.DeliveryFailure != nil {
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
		if unknown.Workspace.Refused != 1 || strings.TrimSpace(unknown.Stdout) != databaseGuestRefusal(shell.ErrUnknownName) {
			t.Fatalf("%s: guest refusal %q refused=%d want %q", mode, unknown.Stdout, unknown.Workspace.Refused, databaseGuestRefusal(shell.ErrUnknownName))
		}
		for _, attempt := range []string{
			"open(os.environ[\"db\"] + \"/django.db\", \"rb\").read(16)",
			"import shutil; shutil.copy(os.environ[\"db\"] + \"/django.db\", \"copy.db\")",
			"os.unlink(os.environ[\"db\"] + \"/django.db\")",
		} {
			out, err := run("import os\n" + attempt + "\n")
			refusal, refused := guidance.RefusalFromError(err)
			if out.Stop == nil || out.Stop.Code != pythonruntime.StopDatabaseProtected || refused && refusal.Code() != string(pythonruntime.StopDatabaseProtected) {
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
