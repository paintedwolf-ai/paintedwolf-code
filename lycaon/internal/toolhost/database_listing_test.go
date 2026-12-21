package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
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
			probes = append(probes, `printf data > "$db_2/root.db"`, `printf data > "$db/root.db"`,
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

// The records entry is in every frame, whatever roots it holds. It resolves
// by mount identity, keeps only TEMP objects and never touches session storage.
func TestRecordsEntryInEveryFrame(t *testing.T) {
	relation, key := keyedSourceRelation(t)
	records := `"$db/` + workspace.RecordsName + `"`
	for _, session := range []struct {
		name   string
		labels []string
	}{
		{"no root", nil},
		{"one root", []string{"root"}},
		{"root labeled like the entry", []string{strings.TrimSuffix(workspace.RecordsName, ".db")}},
		{"root labeled like the entry in another case", []string{strings.ToUpper(strings.TrimSuffix(workspace.RecordsName, ".db"))}},
		{"root labeled with .db suffix", []string{workspace.RecordsName}},
		{"root labeled in preview namespace", []string{"preview-1"}},
	} {
		t.Run(session.name, func(t *testing.T) {
			f, private, frame, launches := recordsFixture(t, session.labels)
			names := []string{workspace.RecordsName}
			for _, e := range frame.Entries() {
				if workspace.ReservedOperand(e.Name) {
					t.Fatalf("root %q took reserved operand %q", e.Label, e.Name)
				}
				names = append(names, e.Name)
			}
			slices.Sort(names)
			entry, err := frame.Lookup(workspace.RecordsName)
			if err != nil || !entry.Records() || entry.RootID() != "" {
				t.Fatalf("records lookup %+v %v", entry, err)
			}
			for _, probe := range []struct{ script, want string }{
				{`ls "$db"`, strings.Join(names, "\n") + "\n"},
				{`stat -c '%s' ` + records, "0\n"},
				{`sqlite3 ` + records + ` 'CREATE TEMP TABLE t(x); INSERT INTO t VALUES(7); SELECT x FROM t'`, "7\n"},
				{`cd "$db" && sqlite3 ` + workspace.RecordsName + ` 'SELECT 19'`, "19\n"},
				{`mkdir -p nested/sub && cd nested/sub && sqlite3 "$db/` + workspace.RecordsName + `" 'SELECT 23'`, "23\n"},
			} {
				got := callComposedProgram(t, f, probe.script)
				if got.Status != 0 || got.Stdout != probe.want {
					t.Fatalf("%s: %+v", probe.script, got)
				}
			}
			for _, script := range []string{
				`sqlite3 ` + records + ` 'CREATE TABLE kept(x)'`,
				`sqlite3 ` + records + ` 'CREATE VIEW kept AS SELECT 1'`,
				`sqlite3 ` + records + ` 'SELECT 1 FROM ` + relation + ` WHERE 0'`,
			} {
				if got := callComposedProgram(t, f, script); got.Status == 0 || got.CompletedEffects != 0 {
					t.Fatalf("records entry accepted %s: %+v", script, got)
				}
			}
			for _, e := range frame.Entries() {
				root := `"$db/` + e.Name + `"`
				direct := callComposedProgram(t, f, `sqlite3 -readonly `+root+` 'SELECT count(*) FROM `+relation+`'`)
				for _, script := range []string{
					`sqlite3 -readonly ` + root + ` "ATTACH '$db/` + workspace.RecordsName + `' AS records; SELECT count(*) FROM ` + relation + `"`,
					`sqlite3 ` + records + ` "ATTACH '$db/` + e.Name + `' AS peer; SELECT count(*) FROM peer.` + relation + `"`,
					`sqlite3 ` + records + ` "ATTACH '$db/` + e.Name + `' AS peer; CREATE TEMP TABLE seen AS SELECT ` + key + ` FROM peer.` + relation + `; SELECT count(*) FROM seen JOIN peer.` + relation + ` r ON r.` + key + ` = seen.` + key + `"`,
				} {
					got := callComposedProgram(t, f, script)
					if direct.Status != 0 || got.Status != 0 || got.Stdout != direct.Stdout {
						t.Fatalf("%s: %+v, direct %+v", script, got, direct)
					}
				}
			}
			requireRecordsRefusals(t, f, launches)
			if entries, err := os.ReadDir(private); err != nil || len(entries) != 0 {
				t.Fatal("records entry touched session storage", entries, err)
			}
		})
	}
}

// The records entry is one of the four additional attachments, in either
// direction.
func TestRecordsEntryCountsTowardAttachments(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"a", "b", "c", "d", "e"})
	var roots []string
	for _, e := range frame.Entries() {
		roots = append(roots, e.Name)
	}
	attach := func(names ...string) string {
		var b strings.Builder
		for i, name := range names {
			b.WriteString("ATTACH '$db/" + name + "' AS p" + string(rune('a'+i)) + "; ")
		}
		return b.String()
	}
	for _, main := range []string{roots[0], workspace.RecordsName} {
		peers := []string{workspace.RecordsName, roots[1], roots[2], roots[3], roots[4]}
		if main == workspace.RecordsName {
			peers = roots[:5]
		}
		base := `sqlite3 -readonly "$db/` + main + `" "`
		if got := callComposedProgram(t, f, base+attach(peers[:4]...)+`SELECT 4"`); got.Status != 0 || got.Stdout != "4\n" {
			t.Fatalf("four attachments from %s: %+v", main, got)
		}
		if got := callComposedProgram(t, f, base+attach(peers...)+`SELECT 5"`); got.Status == 0 || got.Stdout != "" {
			t.Fatalf("fifth attachment from %s: %+v", main, got)
		}
	}
}

func recordsFixture(t *testing.T, labels []string) (*programtest.Fixture, string, *workspace.Frame, *atomic.Int32) {
	t.Helper()
	f := newComposedProgramFixture(t)
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}}}
	var sources []projectroot.RootRef
	for i, label := range labels {
		id := "r" + string(rune('1'+i))
		dir := f.Dir
		if i > 0 {
			dir = t.TempDir()
		}
		testutil.FailErr(t, "root source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n"), 0600))
		reg.Roots = append(reg.Roots, workspace.Root{ID: id, Label: label, Variable: label, Authority: id, Visible: true})
		sources = append(sources, projectroot.RootRef{ID: id, Label: label, Path: dir, IsPrimary: i == 0})
	}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "private directory", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	var launches atomic.Int32
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = frame
		if len(sources) > 0 {
			tc.Source.Roots = sources
		}
		tc.Source.RecordViewProcess = func(int) error { launches.Add(1); return nil }
	}
	return f, private, frame, &launches
}

// keyedSourceRelation picks a source relation with a single-column key, so a
// join on that key matches each row exactly once.
func keyedSourceRelation(t *testing.T) (string, string) {
	t.Helper()
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	for _, o := range objects {
		var keys []string
		for _, c := range o.Columns {
			if c.Key > 0 {
				keys = append(keys, c.Name)
			}
		}
		if o.Kind == schema.Graph && len(keys) == 1 {
			return o.Name, keys[0]
		}
	}
	t.Fatal("schema declares no keyed source relation")
	return "", ""
}

// The entry has the file semantics of a root entry: no raw access, no
// alternate spelling and never a device sqlite3.
func requireRecordsRefusals(t *testing.T, f *programtest.Fixture, launches *atomic.Int32) {
	t.Helper()
	name := workspace.RecordsName
	for _, group := range []struct {
		code    string
		scripts []string
	}{
		{"COMMAND_DATABASE_STOPPED", []string{
			`sqlite3 -readonly "file:$db/` + name + `?mode=ro" 'select 5'`,
			`sqlite3 -readonly "$db/../` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/./` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/` + name + `-journal" 'select 5'`,
		}},
		{"COMMAND_OPERAND_INVALID", []string{
			`cat "$db/` + name + `"`,
			`printf fail > "$db/` + name + `"`,
			`sqlite3 -readonly "$db/` + name + `" 'select 3' >> "$db/` + name + `"`,
			`cp "$db/` + name + `" copied.db`,
			`mv "$db/` + name + `" moved.db`,
			`rm "$db/` + name + `"`,
			`ln -sr "$db/` + name + `" relative-link`,
		}},
		// A root entry gives the same codes for both link forms.
		{"SURVEY_PATH_ESCAPE", []string{
			`ln -s "$db/` + name + `" linked.db`,
		}},
	} {
		for _, script := range group.scripts {
			raw, err := f.Call(t, t.Context(), script)
			requireDatabasePathRefusal(t, script, raw, err, group.code)
			if seen := f.Executions(t)["command"]; seen != "" || launches.Load() != 0 {
				t.Fatalf("%s reached external dispatch %q launches=%d", script, seen, launches.Load())
			}
		}
	}
}

// The read-only records mount coexists with writable roots across command,
// real Portable Python guest execution, narrowed access, live recovery, and a
// truly rootless session (empty Source.Roots) without widening writable authority.
func TestRecordsEntrySideBySideCommandPythonAndRecovery(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover verified guest", err)
	py, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	defer func() { testutil.FailErr(t, "close guest", py.Close(t.Context())) }()

	ordinaryHelp, err := py.ExecuteTool(t.Context(), portablepython.ToolRequest{Mode: pythonruntime.ModeModule, Module: "portablepython.help", Args: []string{"sqlite3"}})
	testutil.FailErr(t, "ordinary sqlite3 help", err)
	if ordinaryHelp.Stdout == "" {
		t.Fatal("missing ordinary sqlite3 help")
	}

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))

	// Shared stock reach with writable command + python profile (both query and write sqlite3 modes).
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "write": true}})
	ctx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "command", "python").WithProgramTable(programs))
	writableProfile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}

	t.Run("writable-root-narrowed-and-recovery", func(t *testing.T) {
		verifyWritableRootAndNarrowedRecords(t, ctx, py, writableProfile, ordinaryHelp.Stdout)
	})
	t.Run("truly-rootless-session", func(t *testing.T) {
		verifyTrulyRootlessRecords(t, ctx, py, writableProfile, ordinaryHelp.Stdout)
	})
	t.Run("rootless-with-attachment-resolver", func(t *testing.T) {
		verifyRootlessWithAttachmentResolver(t, ctx, writableProfile)
	})
}

func wireRecordsRecovery(t *testing.T, f *programtest.Fixture) *[]oar.ResolvedSteps {
	t.Helper()
	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "load oar", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)
	f.Runtime.Executor.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{
		Pipeline: pipeline,
		Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil),
	})
	t.Cleanup(func() { f.Runtime.Executor.Rejections.SetBlockPlane(nil) })
	var observed []oar.ResolvedSteps
	key := t.Name()
	oar.ActiveNextStepObservers.Store(key, oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
		if r.ID == "COMMAND_DATABASE_STOPPED" {
			observed = append(observed, steps)
		}
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(key) })
	return &observed
}

func runRecordsGuest(t *testing.T, ctx context.Context, f *programtest.Fixture, runner *portablePythonRunner, args map[string]any) portablepython.ToolResponse {
	t.Helper()
	raw, err := f.Invoke(t, ctx, "python", args, runner.Run)
	testutil.FailErr(t, "invoke python guest", err)
	var out portablepython.ToolResponse
	testutil.FailErr(t, "decode python guest", json.Unmarshal([]byte(raw), &out))
	if out.ExitCode != 0 || !out.CleanCompletion {
		t.Fatalf("unclean python guest execution: %s", raw)
	}
	return out
}

func verifyWritableRootAndNarrowedRecords(t *testing.T, ctx context.Context, py *portablepython.Service, writableProfile sandbox.ToolProfile, ordinaryHelp string) {
	t.Helper()
	f, _, frame, _ := recordsFixture(t, []string{"root", "peer"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecordsRecovery(t, f)

	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	records := `"$db/` + workspace.RecordsName + `"`

	// Command route: root.db is genuinely writable while records.db stays read-only.
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || got.Stdout != "peer.db\nrecords.db\nroot.db\n" {
		t.Fatalf("command ls: %+v", got)
	}
	if got := callComposedProgram(t, f, `sqlite3 "$db/root.db" 'CREATE VIEW saved_calls AS SELECT path, callee FROM calls'`); got.Status != 0 {
		t.Fatalf("writable root.db refused CREATE VIEW: %+v", got)
	}
	// Live recovery on records.db persistent DDL under a writable profile.
	*observed = nil
	rawRec, err := f.Call(t, ctx, `sqlite3 `+records+` 'CREATE TABLE forbidden(x)'`)
	testutil.FailErr(t, "call records DDL", err)
	var recOut command.ProgramOutcome
	testutil.FailErr(t, "decode records DDL", json.Unmarshal([]byte(rawRec), &recOut))
	if recOut.Status == 0 || recOut.CompletedEffects != 0 || recOut.UncertainEffects != 0 || recOut.Refusal == nil || recOut.Refusal.Code != "COMMAND_DATABASE_STOPPED" || recOut.Refusal.Details["database_kind"] != string(shell.ReadOnly) || len(*observed) != 1 || len((*observed)[0].Calls) != 0 {
		t.Fatalf("records live recovery: outcome=%+v refusal=%+v observed=%+v", recOut, recOut.Refusal, *observed)
	}
	// Live recovery on writable root.db unknown table points at calls and executes cleanly.
	*observed = nil
	rawMiss, err := f.Call(t, ctx, `sqlite3 "$db/root.db" 'SELECT * FROM missing'`)
	testutil.FailErr(t, "call missing table", err)
	var missOut command.ProgramOutcome
	testutil.FailErr(t, "decode missing table", json.Unmarshal([]byte(rawMiss), &missOut))
	if missOut.Status == 0 || missOut.CompletedEffects != 0 || missOut.Refusal == nil || missOut.Refusal.Code != "COMMAND_DATABASE_STOPPED" || missOut.Refusal.Details["database_kind"] != string(shell.UnknownObject) || len(*observed) != 1 || len((*observed)[0].Calls) != 1 {
		t.Fatalf("root live recovery: outcome=%+v refusal=%+v observed=%+v", missOut, missOut.Refusal, *observed)
	}
	recoveryCmd, _ := (*observed)[0].Calls[0].Args["command"].(string)
	if got := callComposedProgram(t, f, recoveryCmd); got.Status != 0 || !strings.Contains(got.Stdout, "calls") {
		t.Fatalf("root recovery command %q failed: %+v", recoveryCmd, got)
	}

	// Host-boundary check: all visible roots + records.db are authorized in order.
	allTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
	}
	f.Configure(&allTC)
	allRoots := make([]pythondocuments.HostRootConfig, 0, len(allTC.Source.Roots))
	for _, r := range allTC.Source.Roots {
		allRoots = append(allRoots, pythondocuments.HostRootConfig{ID: r.ID, Dir: r.Path})
	}
	allProvider := pythonDatabases(ctx, f.Boundary, allTC, allRoots, "python")
	if allProvider == nil {
		t.Fatal("all-roots host boundary returned nil provider")
	}
	allDBs, err := allProvider(ctx, "all-boundary-check")
	testutil.FailErr(t, "all-roots host boundary", err)
	if !slices.Equal(allDBs.Order, []string{"root.db", "peer.db", workspace.RecordsName}) {
		t.Fatalf("all-roots host boundary order: %+v", allDBs.Order)
	}

	// Real Portable Python guest: all roots + records.db side by side with exact
	// typed sqlite3.DatabaseError codes, no-effect checks, and structured refusal counts.
	allCode := `import os, sqlite3
from pathlib import Path
dbdir = Path(os.environ["db"])
with sqlite3.connect(dbdir / "root.db") as rdb:
    assert rdb.execute("SELECT path, callee FROM saved_calls").fetchall() == [("main.go", "helper")]
    rdb.execute("ATTACH DATABASE ? AS rec", (str(dbdir / "records.db"),))
    assert rdb.execute("SELECT count(*) FROM saved_calls").fetchone() == (1,)
    rdb.execute("DETACH DATABASE rec")
    try:
        rdb.execute("CREATE TABLE forbidden_root(x)")
        raise AssertionError("root.db accepted write in python")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("read_only",), repr(err)
    assert rdb.execute("SELECT name FROM sqlite_master WHERE name = 'forbidden_root'").fetchall() == []
with sqlite3.connect(dbdir / "peer.db") as pdb:
    assert pdb.execute("SELECT count(*) FROM files").fetchone() == (1,)
with sqlite3.connect(dbdir / "records.db") as rec:
    assert rec.execute("SELECT 19").fetchone() == (19,)
    rec.execute("CREATE TEMP TABLE t(x)")
    rec.execute("INSERT INTO t VALUES (7)")
    assert rec.execute("SELECT x FROM t").fetchone() == (7,)
    rec.execute("ATTACH DATABASE ? AS mainroot", (str(dbdir / "root.db"),))
    assert rec.execute("SELECT count(*) FROM mainroot.saved_calls").fetchone() == (1,)
    rec.execute("DETACH DATABASE mainroot")
    try:
        rec.execute("CREATE TABLE forbidden_rec(x)")
        raise AssertionError("records.db accepted write in python")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("read_only",), repr(err)
    assert rec.execute("SELECT name FROM sqlite_master WHERE name = 'forbidden_rec'").fetchall() == []
    try:
        rec.execute("SELECT 1 FROM calls")
        raise AssertionError("records.db exposed source relation in python")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("unknown_object",), repr(err)
print("all-ok")
`
	if out := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": allCode}); out.Stdout != "all-ok\n" || out.Workspace.Partial != 0 || out.Workspace.Refused != 3 {
		t.Fatalf("all-roots python guest: %+v", out)
	}
	// Behavioral help evidence in a rooted session: execute the emitted Python
	// example block and verify its connection header actually opens root.db.
	helpAll := runRecordsGuest(t, ctx, f, runner, map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
	managedHelp, ok := strings.CutPrefix(helpAll.Stdout, ordinaryHelp+"\n")
	if !ok {
		t.Fatalf("rooted sqlite3 help did not append workspace guidance after ordinary help")
	}
	helpHeader := databasePythonHeader(t, managedHelp)
	helpBlocks := databaseBlocks(t, managedHelp)["python"]
	if len(helpBlocks) != 1 || helpHeader == "" {
		t.Fatalf("rooted sqlite3 help missing single executable Python block: %q", managedHelp)
	}
	if execHelp := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": helpBlocks[0]}); execHelp.Workspace.Partial != 0 || execHelp.Workspace.Refused != 0 || execHelp.Workspace.Statements == 0 {
		t.Fatalf("rooted sqlite3 help example did not execute cleanly: %+v", execHelp)
	}
	helpProbe := helpHeader + "\n    assert db.execute(\"SELECT path, callee FROM saved_calls\").fetchall() == [(\"main.go\", \"helper\")]\nprint(\"help-root-ok\")\n"
	if probeOut := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": helpProbe}); probeOut.Stdout != "help-root-ok\n" || probeOut.Workspace.Partial != 0 || probeOut.Workspace.Refused != 0 {
		t.Fatalf("rooted sqlite3 help connection did not open root.db: %+v", probeOut)
	}

	verifyNarrowedAndShadowedRecords(t, ctx, f, frame, runner, allRoots)
}

func verifyNarrowedAndShadowedRecords(t *testing.T, ctx context.Context, f *programtest.Fixture, frame *workspace.Frame, runner *portablePythonRunner, allRoots []pythondocuments.HostRootConfig) {
	t.Helper()
	// Narrowed access: drop peer from Source.Roots; root.db and records.db remain
	// available at the host boundary and in the real guest while peer.db is omitted
	// from permitted roots and refused with typed error on both connect and ATTACH.
	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = tc.Source.Roots[:1]
	}
	narrowTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
	}
	f.Configure(&narrowTC)
	narrowProvider := pythonDatabases(ctx, f.Boundary, narrowTC, allRoots[:1], "python")
	if narrowProvider == nil {
		t.Fatal("narrowed host boundary returned nil provider")
	}
	narrowDBs, err := narrowProvider(ctx, "narrow-boundary-check")
	testutil.FailErr(t, "narrowed host boundary", err)
	if !slices.Equal(narrowDBs.Order, []string{"root.db", workspace.RecordsName}) || narrowDBs.Roots["peer.db"] != "" {
		t.Fatalf("narrowed host boundary order/roots: %+v %+v", narrowDBs.Order, narrowDBs.Roots)
	}
	narrowCode := `import os, sqlite3
from pathlib import Path
dbdir = Path(os.environ["db"])
with sqlite3.connect(dbdir / "root.db") as rdb:
    assert rdb.execute("SELECT count(*) FROM saved_calls").fetchone() == (1,)
    try:
        rdb.execute("CREATE TABLE forbidden_narrow_root(x)")
        raise AssertionError("root.db accepted write under narrowing")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("read_only",), repr(err)
    assert rdb.execute("SELECT name FROM sqlite_master WHERE name = 'forbidden_narrow_root'").fetchall() == []
with sqlite3.connect(dbdir / "records.db") as rec:
    assert rec.execute("SELECT 23").fetchone() == (23,)
    try:
        rec.execute("CREATE TABLE forbidden_narrow(x)")
        raise AssertionError("records.db accepted write under narrowing")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("read_only",), repr(err)
    assert rec.execute("SELECT name FROM sqlite_master WHERE name = 'forbidden_narrow'").fetchall() == []
    try:
        rec.execute("SELECT 1 FROM calls")
        raise AssertionError("records.db exposed source relation under narrowing")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("unknown_object",), repr(err)
    try:
        rec.execute("ATTACH DATABASE ? AS peer", (str(dbdir / "peer.db"),))
        raise AssertionError("narrowed guest attached peer.db")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("execution",), repr(err)
try:
    with sqlite3.connect(dbdir / "peer.db") as pdb:
        pdb.execute("SELECT count(*) FROM files").fetchall()
    raise AssertionError("narrowed guest reached peer.db")
except sqlite3.DatabaseError as err:
    assert type(err) is sqlite3.DatabaseError and err.args == ("execution",), repr(err)
print("narrow-ok")
`
	if out := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": narrowCode}); out.Stdout != "narrow-ok\n" || out.Workspace.Partial != 0 || out.Workspace.Refused != 5 {
		t.Fatalf("narrowed python guest: %+v", out)
	}

	// Shadow-import protection remains enforced when a workspace root exists.
	shadow := filepath.Join(f.Dir, "sqlite3.py")
	testutil.FailErr(t, "write shadow sqlite3.py", os.WriteFile(shadow, []byte("x = 1\n"), 0600))
	defer func() { _ = os.Remove(shadow) }()
	shadowTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true}}},
	}
	if projectpaths.WorkspaceImportAvailable(ctx, shadowTC, f.Boundary) {
		t.Fatal("WorkspaceImportAvailable allowed shadowed sqlite3.py")
	}
	if p := pythonDatabases(ctx, f.Boundary, shadowTC, []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.Dir}}, "python"); p != nil {
		t.Fatal("pythonDatabases bypassed shadow-import protection")
	}
}

func verifyTrulyRootlessRecords(t *testing.T, ctx context.Context, py *portablepython.Service, writableProfile sandbox.ToolProfile, ordinaryHelp string) {
	t.Helper()
	f, noRootPrivate, noRootFrame, _ := recordsFixture(t, nil)
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecordsRecovery(t, f)

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = nil
		tc.Source.ActiveRootID = ""
	}

	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)

	records := `"$db/` + workspace.RecordsName + `"`

	// Command surface in truly rootless session (default cwd resolves to virtual /$db).
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || got.Stdout != workspace.RecordsName+"\n" {
		t.Fatalf("rootless command ls: %+v", got)
	}
	if got := callComposedProgram(t, f, `sqlite3 `+records+` 'CREATE TEMP TABLE t(x); INSERT INTO t VALUES(7); SELECT x FROM t'`); got.Status != 0 || got.Stdout != "7\n" {
		t.Fatalf("rootless command sqlite3 TEMP: %+v", got)
	}
	// Live recovery on persistent DDL in truly rootless session.
	*observed = nil
	rawDDL, err := f.Call(t, ctx, `sqlite3 `+records+` 'CREATE TABLE forbidden(x)'`)
	testutil.FailErr(t, "rootless records DDL", err)
	var ddlOut command.ProgramOutcome
	testutil.FailErr(t, "decode rootless DDL", json.Unmarshal([]byte(rawDDL), &ddlOut))
	if ddlOut.Status == 0 || ddlOut.CompletedEffects != 0 || ddlOut.Refusal == nil || ddlOut.Refusal.Code != "COMMAND_DATABASE_STOPPED" || ddlOut.Refusal.Details["database_kind"] != string(shell.ReadOnly) || len(*observed) != 1 || len((*observed)[0].Calls) != 0 {
		t.Fatalf("rootless live recovery: outcome=%+v refusal=%+v observed=%+v", ddlOut, ddlOut.Refusal, *observed)
	}

	// Real Portable Python guest in truly rootless session (no host roots mounted)
	// with exact typed sqlite3.DatabaseError codes and structured refusal counts.
	rootlessCode := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as rec:
    assert rec.execute("SELECT 19").fetchone() == (19,)
    rec.execute("CREATE TEMP TABLE t(x)")
    rec.execute("INSERT INTO t VALUES (11)")
    assert rec.execute("SELECT x FROM t").fetchone() == (11,)
    try:
        rec.execute("CREATE TABLE forbidden_rootless(x)")
        raise AssertionError("rootless records.db accepted write in python")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("read_only",), repr(err)
    assert rec.execute("SELECT name FROM sqlite_master WHERE name = 'forbidden_rootless'").fetchall() == []
    try:
        rec.execute("SELECT 1 FROM calls")
        raise AssertionError("rootless records.db exposed source relation")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("unknown_object",), repr(err)
    try:
        rec.execute("ATTACH DATABASE ? AS unauth", (str(Path(os.environ["db"]) / "root.db"),))
        raise AssertionError("rootless records.db attached unauthorized root.db")
    except sqlite3.DatabaseError as err:
        assert type(err) is sqlite3.DatabaseError and err.args == ("execution",), repr(err)
print("rootless-ok")
`
	if out := runRecordsGuest(t, ctx, f, runner, map[string]any{"code": rootlessCode}); out.Stdout != "rootless-ok\n" || out.Workspace.Partial != 0 || out.Workspace.Refused != 3 {
		t.Fatalf("rootless python guest: %+v", out)
	}
	// Structured guidance consistency: buildPortablePythonRequest omits WorkspaceHelp
	// when no workspace root is matched, authorizes only records.db, and
	// portablepython.help sqlite3 emits only the ordinary manifest help.
	rootlessHelpTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: noRootFrame, SessionScratchDir: t.TempDir()},
	}
	req := buildPortablePythonRequest(ctx, f.Boundary, pythonhttp.HTTPAuthority{}, nil, rootlessHelpTC, "python", true)
	if req.WorkspaceHelp != nil || req.Databases == nil {
		t.Fatalf("rootless python request: WorkspaceHelp=%v Databases=%v, want nil help and non-nil Databases", req.WorkspaceHelp != nil, req.Databases != nil)
	}
	rootlessDBs, err := req.Databases(ctx, "rootless-boundary-check")
	testutil.FailErr(t, "rootless host boundary", err)
	if !slices.Equal(rootlessDBs.Order, []string{workspace.RecordsName}) {
		t.Fatalf("rootless host boundary order: %+v", rootlessDBs.Order)
	}
	helpRootless := runRecordsGuest(t, ctx, f, runner, map[string]any{"module": "portablepython.help", "args": []string{"sqlite3"}})
	if helpRootless.Stdout != ordinaryHelp {
		t.Fatalf("rootless sqlite3 help appended workspace guidance: got %d bytes, want ordinary %d bytes", len(helpRootless.Stdout), len(ordinaryHelp))
	}

	// Eligibility check preserved: revoking python capability denies WorkspaceImportAvailable
	// and pythonDatabases even in a truly rootless session.
	noPyProfile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{noPyProfile} })
	if projectpaths.WorkspaceImportAvailable(ctx, rootlessHelpTC, f.Boundary) {
		t.Fatal("WorkspaceImportAvailable bypassed DatabasePythonAllowed in rootless session")
	}
	if p := pythonDatabases(ctx, f.Boundary, rootlessHelpTC, nil, "python"); p != nil {
		t.Fatal("pythonDatabases bypassed eligibility in rootless session")
	}

	// Rootless records mount never touches session storage.
	if entries, err := os.ReadDir(noRootPrivate); err != nil || len(entries) != 0 {
		t.Fatalf("rootless records mount wrote session storage %s: %v %v", noRootPrivate, entries, err)
	}
}

// Verify execution and live OAR recovery when visible roots are empty and
// ResolveProtectedAttachment is installed (as production toolcontext does from
// base project roots): default scratch, explicit database cwd, and a lookalike
// host directory ending in /@db.
func verifyRootlessWithAttachmentResolver(t *testing.T, ctx context.Context, writableProfile sandbox.ToolProfile) {
	t.Helper()
	f, noRootPrivate, noRootFrame, _ := recordsFixture(t, nil)
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{writableProfile} })
	defer f.Boundary.SetProfileSource(nil)
	observed := wireRecordsRecovery(t, f)

	origConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		origConfigure(tc)
		tc.Source.Roots = nil
		tc.Source.ActiveRootID = ""
		tc.Files.ResolveProtectedAttachment = func(_ context.Context, name string) (string, error) {
			path, _, err := projectpaths.ResolveProtectedAttachmentPath(nil, name, false)
			return path, err
		}
	}

	records := `"$db/` + workspace.RecordsName + `"`

	// 1. Default cwd (empty -> @scratch): execution and live OAR recovery both succeed.
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || got.Stdout != workspace.RecordsName+"\n" {
		t.Fatalf("rootless+resolver default scratch ls: %+v", got)
	}
	if got := callComposedProgram(t, f, `sqlite3 `+records+` 'SELECT 19'`); got.Status != 0 || got.Stdout != "19\n" {
		t.Fatalf("rootless+resolver default scratch sqlite3: %+v", got)
	}
	*observed = nil
	rawScratchDDL, err := f.Call(t, ctx, `sqlite3 `+records+` 'CREATE TABLE forbidden(x)'`)
	testutil.FailErr(t, "rootless+resolver default scratch DDL", err)
	var scratchDDLOut command.ProgramOutcome
	testutil.FailErr(t, "decode rootless+resolver scratch DDL", json.Unmarshal([]byte(rawScratchDDL), &scratchDDLOut))
	if scratchDDLOut.Status == 0 || scratchDDLOut.CompletedEffects != 0 || scratchDDLOut.Refusal == nil || scratchDDLOut.Refusal.Code != "COMMAND_DATABASE_STOPPED" || scratchDDLOut.Refusal.Details["database_kind"] != string(shell.ReadOnly) || len(*observed) != 1 || len((*observed)[0].Calls) != 0 {
		t.Fatalf("rootless+resolver scratch live recovery: outcome=%+v refusal=%+v observed=%+v", scratchDDLOut, scratchDDLOut.Refusal, *observed)
	}

	// 2. Explicit database cwd ("$db"): execution and live OAR recovery both succeed.
	rawDBExec, err := f.CallArgs(t, ctx, map[string]any{"command": `sqlite3 ` + workspace.RecordsName + ` 'SELECT 29'`, "cwd": "$db"})
	testutil.FailErr(t, "rootless+resolver explicit $db cwd sqlite3", err)
	var dbExecOut command.ProgramOutcome
	testutil.FailErr(t, "decode explicit $db cwd sqlite3", json.Unmarshal([]byte(rawDBExec), &dbExecOut))
	if dbExecOut.Status != 0 || dbExecOut.Stdout != "29\n" {
		t.Fatalf("rootless+resolver explicit $db cwd sqlite3: %+v", dbExecOut)
	}
	*observed = nil
	rawDBDDL, err := f.CallArgs(t, ctx, map[string]any{"command": `sqlite3 ` + workspace.RecordsName + ` 'CREATE TABLE forbidden(x)'`, "cwd": "$db"})
	testutil.FailErr(t, "rootless+resolver explicit $db cwd DDL", err)
	var dbDDLOut command.ProgramOutcome
	testutil.FailErr(t, "decode explicit $db cwd DDL", json.Unmarshal([]byte(rawDBDDL), &dbDDLOut))
	if dbDDLOut.Status == 0 || dbDDLOut.CompletedEffects != 0 || dbDDLOut.Refusal == nil || dbDDLOut.Refusal.Code != "COMMAND_DATABASE_STOPPED" || dbDDLOut.Refusal.Details["database_kind"] != string(shell.ReadOnly) || len(*observed) != 1 || len((*observed)[0].Calls) != 0 {
		t.Fatalf("rootless+resolver explicit $db live recovery: outcome=%+v refusal=%+v observed=%+v", dbDDLOut, dbDDLOut.Refusal, *observed)
	}

	// 3. Lookalike host directory ending in /@db is refused before program execution (PROJECT_HAS_NO_ROOTS).
	lookalike := filepath.Join(t.TempDir(), "@"+noRootFrame.Namespace())
	testutil.FailErr(t, "mkdir lookalike", os.MkdirAll(lookalike, 0o700))
	rawLookalike, err := f.CallArgs(t, ctx, map[string]any{"command": `ls`, "cwd": lookalike})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != "PROJECT_HAS_NO_ROOTS" || rawLookalike != "" {
		t.Fatalf("lookalike cwd %q: raw=%q err=%v, want PROJECT_HAS_NO_ROOTS rejection", lookalike, rawLookalike, err)
	}

	if entries, err := os.ReadDir(noRootPrivate); err != nil || len(entries) != 0 {
		t.Fatalf("rootless+resolver records mount wrote session storage %s: %v %v", noRootPrivate, entries, err)
	}
}
