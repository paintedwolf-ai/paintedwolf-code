package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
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
		testutil.FailErr(t, "bind native catalog operation", f.Runtime.Registry.RegisterOperation(operation))
	}
	ctx := t.Context()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "bundled approval rules", err)
	defer store.Close()
	gate := &databaseListingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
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
	check(direct, "list_dir", "peer.db\nroot.db\n")
	check(glob, "list_dir", dir+"peer.db\n"+dir+"root.db\n")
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
	check(direct, "list_dir", "root.db\n")
	check(glob, "list_dir", dir+"root.db\n")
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
	testutil.FailErr(t, "bind listing", f.Runtime.Registry.RegisterOperation("list_dir"))
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "bundled rules", err)
	defer store.Close()
	gate := &databaseListingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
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
		{`ls "$db_2"`, "db.db\n", false},
		{`ls @db_2`, "db.db\n", false},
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
		testutil.FailErr(t, "register "+name, f.Runtime.Registry.RegisterOperation(name))
	}
	ctx := t.Context()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "rules", err)
	defer store.Close()
	gate := &databaseListingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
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
		probes := []string{
			`p="${db_2}./@db/root.db"; cat "$p"`,
			`p="${db_2}./@db"; p+=/root.db; cat "$p"`,
			`p=("${db_2}./@db/root.db" ./@db/root.db); cat "${p[0]}"`,
			`p=(./@db/root.db); p+=("${db_2}./@db/root.db"); cat "${p[@]}"`,
			`p[4]="${db_2}./@db/root.db"; cat "${p[@]:0:1}"`,
			`p[4]="${db_2}./@db/root.db"; other="${p[4]}"; cat "$other"`,
			`find "$db/root.db" -type f -name "*.py" -print0 | xargs -0 grep -l "symbol" | head -n 200`,
			`find "$db" -type f`, `find @db/no.db`, `find "$db"/*.db`, `find "${db_2}./@db/"*.db`,
			`grep -f "$db/root.db" source.go`, `grep pattern @db/root.db`,
			`cat "$db/root.db"`, `cd @db && find .`, `find "$db_2/root.db"`,
			`cat < "$db/root.db"`, `cat < "$db_2/root.db"`,
			`grep -F './@db/root.db' "${db_2}./@db/root.db"`,
			`git -C "$db_2/root.db" status`, `git status -- "$db/root.db"`,
			`git status "$db/root.db"`, `git ls-files "$db_2/root.db"`, `git blame @db/root.db`,
			`git grep symbol -- @db/root.db`,
			`source "$db_2/root.db"`, `source "$db/root.db"`,
			`sed -f "${db_2}./@db/root.db" source.go`,
		}
		if !ask {
			old := secretmatch.ReferenceToken("01020304-0102-0304-0506-0708090a0b0c")
			newRef := secretmatch.ReferenceToken("01020304-0102-0304-0506-0708090a0b0d")
			probes = append(probes,
				`FZF_DEFAULT_OPTS_FILE="$db/root.db" fzf --filter foo`,
				`FZF_DEFAULT_OPTS_FILE="$db_2/root.db" fzf --filter foo`,
				`export FZF_DEFAULT_OPTS_FILE="$db_2/root.db"; fzf --filter foo`,
				`fzf --history "$db/root.db" --filter foo`,
				`fzf --history="$db_2/root.db" --filter foo`,
				`path="$db_2/root.db"; fzf --history "$path" --filter foo`,
				`FZF_DEFAULT_OPTS="--history=$db_2/root.db" fzf --filter foo`,
				`sed -i 's|^API_KEY=`+old+`$|API_KEY=`+newRef+`|' "$db_2/root.db"`,
				`yq -i --arg v '`+newRef+`' '.database.password = $v' "$db_2/root.db"`,
				`printf data > "$db_2/root.db"`, `printf data > "$db/root.db"`,
				`patch -d "$db_2/root.db" -i update`, `tar -cf archive.tar -C . @db/root.db`,
				`external -- curl -T "$db_2/root.db" http://127.0.0.1:9/`,
				`external -- curl -T "$db/root.db" http://127.0.0.1:9/`,
				`curl -T "$db_2/root.db" http://127.0.0.1:9/`, `curl --data-binary "@$db/root.db" http://127.0.0.1:9/`)
		}
		for _, script := range probes {
			raw, err := f.Call(t, ctx, script)
			for _, r := range gate.take() {
				if len(r.targets) != 0 || r.decision != "" {
					t.Errorf("ask=%v %s reached policy %+v", ask, script, r)
				}
			}
			requireDatabasePathRefusal(t, script, raw, err, "COMMAND_OPERAND_INVALID")
			if launches.Load() != 0 {
				t.Fatal("launch on managed operand")
			}
		}
	}
}
