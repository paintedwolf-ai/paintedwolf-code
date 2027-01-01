package promptrender

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

var (
	errFrozenToolNotDeferred     = errors.New("post-load tool is not deferred in frozen plan")
	errFrozenToolNotOffered      = errors.New("tool not offered in frozen cell authority")
	errLoaderCapabilityNotLoaded = errors.New("loader did not load requested capability")
)

type stagedFrame struct {
	frame *workspace.Frame
	refs  []projectroot.RootRef
}

type redirectExecHarness struct {
	fixture       *programtest.Fixture
	ledger        *sourceledger.Store
	mutations     *projectsource.SourceMutationService
	rtWithPython  *toolhost.Runtime
	rtNoPython    *toolhost.Runtime
	stockProfiles []sandbox.ToolProfile
	noSaveProfile []sandbox.ToolProfile
	frames        map[struct {
		count    int
		writable bool
	}]stagedFrame
	calls int
}

func newRedirectRuntime(t *testing.T, f *programtest.Fixture, catalog *extpacks.EffectiveCatalog, svc *portablepython.Service) *toolhost.Runtime {
	t.Helper()
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{Catalog: catalog, PortablePython: svc})
	contractcheck.FailErr(t, "new toolhost runtime", err)
	rt.Commands.SetBackgroundRegistry(f.Background)
	contractcheck.FailErr(t, "bind program services", rt.Commands.SetProgramServices(toolhost.ProgramServices{
		Recorder:       f.Recorder,
		Blobs:          f.Runtime.Blobs,
		Projector:      f.Runtime.Projector,
		Progress:       f.Runtime.Progress,
		Sessions:       f.Runtime.Sessions,
		Provenance:     f.Runtime.Provenance,
		SourceObserver: f.Runtime.SourceObserver,
	}))
	return rt
}

func newRedirectExecHarness(t *testing.T, catalog *extpacks.EffectiveCatalog) *redirectExecHarness {
	t.Helper()
	svc := databaseGuest(t)
	f := programtest.New(t, programtest.Options{})
	root, err := filepath.EvalSymlinks(f.Dir)
	contractcheck.FailErr(t, "canonicalize fixture root", err)
	f.Dir = root
	testdbseed.InsertWorkflowRun(t, f.Database, "run-parent-"+f.Session, "coord-parent-"+f.Session, testdbseed.DefaultProjectID)
	_, err = f.Database.ExecContext(t.Context(), `INSERT INTO project_roots (id,project_id,path,label,is_primary,added_at) VALUES ('r1',?,?,'root',1,?)`, testdbseed.DefaultProjectID, root, timelayout.Format(time.Now().UTC()))
	contractcheck.FailErr(t, "attach durable fixture root", err)
	ledger := sourceledger.New(f.Database, t.TempDir(), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(f.Database, ledger)
	t.Cleanup(func() { contractcheck.FailErr(t, "close source mutation service", mutations.Close()) })
	contractcheck.FailErr(t, "seed source", os.WriteFile(filepath.Join(f.Dir, pythonFixturePath), []byte(pythonFixture), 0o600))
	stockProfiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load stock profiles", err)
	noSave := make([]sandbox.ToolProfile, len(stockProfiles))
	for i, p := range stockProfiles {
		p.DenyTools = append(slices.Clone(p.DenyTools), "write")
		noSave[i] = p
	}
	return &redirectExecHarness{
		fixture:       f,
		ledger:        ledger,
		mutations:     mutations,
		rtWithPython:  newRedirectRuntime(t, f, catalog, svc),
		rtNoPython:    newRedirectRuntime(t, f, catalog, nil),
		stockProfiles: stockProfiles,
		noSaveProfile: noSave,
		frames: map[struct {
			count    int
			writable bool
		}]stagedFrame{},
	}
}

func (h *redirectExecHarness) stageFrame(t *testing.T, visibleCount int, writable bool) (*workspace.Frame, []projectroot.RootRef) {
	t.Helper()
	key := struct {
		count    int
		writable bool
	}{visibleCount, writable}
	if cached, ok := h.frames[key]; ok {
		return cached.frame, cached.refs
	}
	dir := filepath.Join(t.TempDir(), "private")
	contractcheck.FailErr(t, "mkdir private", os.MkdirAll(dir, 0o700))
	wsDir := workspace.NewDirectory(dir, nil)
	t.Cleanup(func() { contractcheck.FailErr(t, "close workspace dir", wsDir.Close()) })

	var roots []workspace.Root
	refs := []projectroot.RootRef{{ID: "r1", Label: "root", Path: h.fixture.Dir, IsPrimary: true}}
	for i := range visibleCount {
		id := fmt.Sprintf("visible-%d", i)
		label := id
		if i == 0 {
			id, label = "visible", "visible"
		}
		ro := !writable || (i == 1 && visibleCount > 1)
		roots = append(roots, workspace.Root{
			ID: id, Label: label, Variable: label, Authority: "one", Visible: true, ReadOnly: ro,
		})
		refs = append(refs, projectroot.RootRef{ID: id, Label: label, Path: h.fixture.Dir})
	}
	scope := workspace.Scope{Project: testdbseed.DefaultProjectID, Session: h.fixture.Session, Actor: "agent"}
	frame, err := wsDir.Capture(t.Context(), fixtureRegistry{workspace.Inventory{Scope: scope, Roots: roots}}, scope)
	contractcheck.FailErr(t, "capture workspace frame", err)
	h.frames[key] = stagedFrame{frame: frame, refs: refs}
	return frame, refs
}

func (h *redirectExecHarness) invokeRaw(t *testing.T, exec DatabaseRedirectExecution, spec DatabaseRedirectSpec) (string, error) {
	t.Helper()
	return h.invokeWithOfferCheck(t, exec, spec, true)
}

func (h *redirectExecHarness) invokeWithOfferCheck(t *testing.T, exec DatabaseRedirectExecution, spec DatabaseRedirectSpec, enforceOffer bool) (string, error) {
	t.Helper()
	rt := h.rtNoPython
	if exec.Python {
		rt = h.rtWithPython
	}
	if exec.Save {
		rt.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return h.stockProfiles })
	} else {
		rt.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return h.noSaveProfile })
	}
	defer rt.Boundary.SetProfileSource(nil)

	offered := slices.Clone(spec.Auth.Offered)
	if exec.AfterLoad && exec.LoadedTool != "" {
		if !spec.Auth.Plan.Deferred(exec.LoadedTool) {
			return "", fmt.Errorf("%w: %q", errFrozenToolNotDeferred, exec.LoadedTool)
		}
		if !slices.Contains(offered, exec.LoadedTool) {
			offered = append(offered, exec.LoadedTool)
		}
	}
	if enforceOffer && !slices.Contains(offered, exec.Tool) {
		return "", fmt.Errorf("%w: %q (offered=%v)", errFrozenToolNotOffered, exec.Tool, offered)
	}

	args := map[string]any{}
	if exec.ArgsJSON != "" {
		if uerr := json.Unmarshal([]byte(exec.ArgsJSON), &args); uerr != nil {
			return "", fmt.Errorf("decode delivered args %q: %w", exec.ArgsJSON, uerr)
		}
	} else {
		switch exec.Tool {
		case "command":
			args["command"] = exec.Command
		case "python":
			args["module"] = exec.Module
		case toolreach.LoaderTool:
			args["need"] = exec.Need
		default:
			return "", fmt.Errorf("unsupported delivered tool %q", exec.Tool)
		}
	}

	h.calls++
	callID := fmt.Sprintf("redirect-exec-%d", h.calls)
	sessionID := h.fixture.Session
	if exec.Tool == toolreach.LoaderTool {
		// Isolate loader activation per cell so an earlier load never masks a missing deferred tool.
		sessionID = fmt.Sprintf("%s-load-%d", h.fixture.Session, h.calls)
	}
	ctx := sandbox.WithSessionID(t.Context(), sessionID)
	callCtx := toolreach.WithRequest(ctx, spec.Auth.Reach)
	frame, refs := h.stageFrame(t, exec.VisibleCount, exec.Writable)
	profile := exec.ProfileID
	if profile == "" {
		profile = "implement"
	}

	contract, _ := toolcontract.Lookup(exec.Tool)
	parent, err := h.fixture.Recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: h.fixture.Session,
		ToolCallID: callID, ToolName: exec.Tool, Args: args, Contract: contract,
	})
	if err != nil {
		return "", fmt.Errorf("begin receipt: %w", err)
	}
	readOnlyTurn := spec.Mode == api.SessionModeAsk || spec.CoordinatingReadOnly || spec.Posture == api.SessionPostureVet
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots: refs, ActiveRootID: refs[0].ID, SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			AskMode:         spec.Mode == api.SessionModeAsk,
			ReadOnly:        readOnlyTurn,
			SourceLedger:    h.ledger,
			SourceMutations: h.mutations,
			Commands:        h.ledger.Commands,
			Observations:    h.ledger.Inventory,
		},
	}
	tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
	tc.Identity.Agent, tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.ToolCallID = profile, testdbseed.DefaultProjectID, sessionID, callID
	if exec.Role == "worker" {
		tc.Identity.ParentSessionID = "coord-parent-" + h.fixture.Session
	}
	tc.Invocation = tools.RecordedInvocation(parent, h.fixture.Recorder, testdbseed.DefaultProjectID, h.fixture.Session, "", callID, exec.Tool, parent.ArgsDigest, contract)
	tc.Host.SessionScratchDir, tc.Host.SessionOutputDir = h.fixture.ScratchDir, h.fixture.OutputDir
	tc.Host.Databases = frame
	tc.Turn.TurnSurfaceID = exec.SurfaceID
	// This runtime has no external server, so its tools are left out of the offer.
	native := slices.DeleteFunc(offered, func(name string) bool {
		_, known := tools.ToolMeta{Name: name}.BindingIdentity()
		return !known
	})
	toolstest.OfferNative(t, &tc.Turn, native...)
	tc.Turn.TurnToolPlan = spec.Auth.Plan

	return rt.Executor.Invoke(callCtx, exec.Tool, args, tc)
}

func (h *redirectExecHarness) execute(t *testing.T, exec DatabaseRedirectExecution, spec DatabaseRedirectSpec) error {
	t.Helper()
	raw, err := h.invokeRaw(t, exec, spec)
	if err != nil {
		return fmt.Errorf("invoke %s(%s): %w", exec.Tool, exec.ArgsJSON, err)
	}
	switch exec.Tool {
	case "command":
		var out command.ProgramOutcome
		if uerr := json.Unmarshal([]byte(raw), &out); uerr != nil {
			return fmt.Errorf("decode command outcome: %w (%q)", uerr, raw)
		}
		if out.Status != 0 {
			return fmt.Errorf("command %q exited %d (stop=%s): stderr=%q raw=%s", exec.Command, out.Status, out.StopCode, out.Stderr, raw)
		}
		if exec.Command == `ls "$db"` && len(strings.Fields(out.Stdout)) != exec.VisibleCount+1 {
			return fmt.Errorf("ls listed %q, want %s and %d visible databases", out.Stdout, recordrelations.RecordsName, exec.VisibleCount)
		}
	case "python":
		var resp portablepython.ToolResponse
		if uerr := json.Unmarshal([]byte(raw), &resp); uerr != nil {
			return fmt.Errorf("decode python outcome: %w (%q)", uerr, raw)
		}
		if !resp.CleanCompletion || resp.ExitCode != 0 || strings.TrimSpace(resp.Stdout) == "" {
			return fmt.Errorf("python module %q failed: clean=%t exit=%d stderr=%q", exec.Module, resp.CleanCompletion, resp.ExitCode, resp.Stderr)
		}
	case toolreach.LoaderTool:
		var res turnload.RequestToolsResult
		if uerr := json.Unmarshal([]byte(raw), &res); uerr != nil {
			return fmt.Errorf("decode loader outcome: %w (%q)", uerr, raw)
		}
		if !slices.Contains(res.Loaded, exec.Need) {
			return fmt.Errorf("%w: need=%q loaded=%v already=%v", errLoaderCapabilityNotLoaded, exec.Need, res.Loaded, res.AlreadyLoaded)
		}
	}
	return nil
}

func assertCommandTypedStop(t *testing.T, raw string, err error, wantCodes ...string) {
	t.Helper()
	if err != nil {
		if reject := toolrejection.AsToolReject(err); reject != nil && slices.Contains(wantCodes, reject.Code.String()) {
			return
		}
		if refusal, ok := guidance.RefusalFromError(err); ok && slices.Contains(wantCodes, refusal.Code().String()) {
			return
		}
		t.Fatalf("unexpected non-typed error %v (want one of %v)", err, wantCodes)
	}
	var out command.ProgramOutcome
	contractcheck.FailErr(t, "decode refused command outcome", json.Unmarshal([]byte(raw), &out))
	if out.Status == 0 || !slices.Contains(wantCodes, out.StopCode) || out.CompletedEffects != 0 {
		t.Fatalf("want typed stop %v with status!=0 and completed_effects=0, got status=%d stop=%q effects=%d raw=%s", wantCodes, out.Status, out.StopCode, out.CompletedEffects, raw)
	}
}

// Every delivered database redirect call across the host-state matrix
// (including worker grants) must execute cleanly under its own frozen
// authority, offered/deferred plan, posture, and staged rights, while
// preserving no-call cells and keeping ordinary save independent of SQL write.
func TestDatabaseRedirectCallsExecute(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := cachedTaughtCalls()
	contractcheck.FailErr(t, "collect taught calls", err)

	if sum.DatabaseRedirectCells == 0 || sum.DatabaseRedirectNoCalls == 0 || len(sum.DatabaseRedirectCalls) == 0 {
		t.Fatalf("incomplete redirect matrix: cells=%d noCalls=%d distinctCalls=%d", sum.DatabaseRedirectCells, sum.DatabaseRedirectNoCalls, len(sum.DatabaseRedirectCalls))
	}
	var seenWorker bool
	var saveOnlyCell, writeOnlyCell *DatabaseRedirectExecution
	quadrants := map[[2]bool]bool{}
	execs := slices.SortedFunc(maps.Keys(sum.DatabaseRedirectCalls), func(a, b DatabaseRedirectExecution) int {
		return cmp.Or(
			cmp.Compare(a.Role, b.Role), cmp.Compare(a.ProfileID, b.ProfileID), cmp.Compare(a.SurfaceID, b.SurfaceID),
			cmp.Compare(a.Mode, b.Mode), cmp.Compare(a.Posture, b.Posture), cmp.Compare(a.AuthDigest, b.AuthDigest),
			cmp.Compare(a.Tool, b.Tool), cmp.Compare(a.ArgsJSON, b.ArgsJSON), cmp.Compare(a.VisibleCount, b.VisibleCount),
		)
	})
	for i := range execs {
		e := execs[i]
		spec := sum.DatabaseRedirectSpecs[e]
		if e.Role == "worker" {
			seenWorker = true
		}
		quadrants[[2]bool{e.Save, e.Writable}] = true
		if e.Role == "worker" && e.ProfileID == "implement" && e.Tool == "command" && !e.AfterLoad && e.VisibleCount == 1 && spec.Mode == api.SessionModeAgent && !spec.CoordinatingReadOnly && spec.Posture == api.SessionPostureBuild && spec.Auth.Reach.RedirectPublication() && spec.Auth.Reach.ProgramMode("sqlite3", "session") {
			if e.Save && !e.Writable && saveOnlyCell == nil {
				saveOnlyCell = &execs[i]
			}
			if !e.Save && e.Writable && writeOnlyCell == nil {
				writeOnlyCell = &execs[i]
			}
		}
	}
	if !seenWorker {
		t.Fatal("delivered redirect calls missing worker grant cells")
	}
	for _, q := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
		if !quadrants[q] {
			t.Fatalf("delivered redirect calls missing (save=%t, writable=%t) quadrant; got %v", q[0], q[1], quadrants)
		}
	}
	if saveOnlyCell == nil || writeOnlyCell == nil {
		t.Fatalf("matrix missing real writable-agent cells for independent save/SQL proofs: saveOnly=%v writeOnly=%v", saveOnlyCell != nil, writeOnlyCell != nil)
	}

	h := newRedirectExecHarness(t, stock.Catalog)
	t.Logf("%d redirect cells (%d no-call) map to %d distinct frozen-authority executions", sum.DatabaseRedirectCells, sum.DatabaseRedirectNoCalls, len(execs))
	for _, e := range execs {
		if err := h.execute(t, e, sum.DatabaseRedirectSpecs[e]); err != nil {
			t.Fatalf("delivered call %+v (from %d cells) failed execution: %v", e, sum.DatabaseRedirectCalls[e], err)
		}
	}
	verifyIndependentSaveAndSQLWrite(t, h, *saveOnlyCell, sum.DatabaseRedirectSpecs[*saveOnlyCell], *writeOnlyCell, sum.DatabaseRedirectSpecs[*writeOnlyCell])
}

func verifyIndependentSaveAndSQLWrite(t *testing.T, h *redirectExecHarness, saveOnly DatabaseRedirectExecution, saveSpec DatabaseRedirectSpec, writeOnly DatabaseRedirectExecution, writeSpec DatabaseRedirectSpec) {
	t.Helper()
	// 1. Real matrix cell with Save=true, Writable=false: ordinary > redirect writes saved.txt;
	//    SQL write fails with typed COMMAND_DATABASE_STOPPED and leaves no table.
	saveCmd := saveOnly
	saveCmd.Command = `sqlite3 -readonly "$db/visible.db" "SELECT 1" > saved.txt`
	saveCmd.ArgsJSON = ""
	contractcheck.FailErr(t, "save-only redirect on read-only DB", h.execute(t, saveCmd, saveSpec))
	savedBytes, err := os.ReadFile(filepath.Join(h.fixture.Dir, "saved.txt"))
	if err != nil || strings.TrimSpace(string(savedBytes)) != "1" {
		t.Fatalf("save-only redirect did not write expected saved.txt: content=%q err=%v", string(savedBytes), err)
	}
	sqlWriteOnRO := saveOnly
	sqlWriteOnRO.Command = `sqlite3 "$db/visible.db" "CREATE TABLE ro_blocked(x INT)"`
	sqlWriteOnRO.ArgsJSON = ""
	raw, err := h.invokeRaw(t, sqlWriteOnRO, saveSpec)
	assertCommandTypedStop(t, raw, err, "COMMAND_DATABASE_STOPPED")
	checkRO := saveOnly
	checkRO.Command = `sqlite3 -readonly "$db/visible.db" "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='ro_blocked'"`
	checkRO.ArgsJSON = ""
	checkRaw, checkErr := h.invokeRaw(t, checkRO, saveSpec)
	contractcheck.FailErr(t, "verify no table created on read-only DB", checkErr)
	var roOut command.ProgramOutcome
	contractcheck.FailErr(t, "decode ro check", json.Unmarshal([]byte(checkRaw), &roOut))
	if roOut.Status != 0 || strings.TrimSpace(roOut.Stdout) != "0" {
		t.Fatalf("read-only DB readback status=%d stdout=%q want status=0 count=0", roOut.Status, roOut.Stdout)
	}

	// 2. Real matrix cell with Save=false, Writable=true: SQL write creates rw_ok;
	//    ordinary > redirect fails with typed denial and creates no blocked.txt.
	sqlWriteOK := writeOnly
	sqlWriteOK.Command = `sqlite3 "$db/visible.db" "CREATE TABLE rw_ok(x INT)"`
	sqlWriteOK.ArgsJSON = ""
	contractcheck.FailErr(t, "SQL write without file-save on writable DB", h.execute(t, sqlWriteOK, writeSpec))
	checkRW := writeOnly
	checkRW.Command = `sqlite3 -readonly "$db/visible.db" "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='rw_ok'"`
	checkRW.ArgsJSON = ""
	rwRaw, rwErr := h.invokeRaw(t, checkRW, writeSpec)
	contractcheck.FailErr(t, "verify rw_ok table created on writable DB", rwErr)
	var rwOut command.ProgramOutcome
	contractcheck.FailErr(t, "decode rw check", json.Unmarshal([]byte(rwRaw), &rwOut))
	if rwOut.Status != 0 || strings.TrimSpace(rwOut.Stdout) != "1" {
		t.Fatalf("writable DB readback status=%d stdout=%q want status=0 count=1", rwOut.Status, rwOut.Stdout)
	}
	fileSaveDenied := writeOnly
	fileSaveDenied.Command = `sqlite3 -readonly "$db/visible.db" .tables > blocked.txt`
	fileSaveDenied.ArgsJSON = ""
	raw, err = h.invokeRaw(t, fileSaveDenied, writeSpec)
	assertCommandTypedStop(t, raw, err, "COMMAND_OPERATION_NOT_ALLOWED", "TOOL_PROFILE_DENIED")
	if _, statErr := os.Stat(filepath.Join(h.fixture.Dir, "blocked.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("denied > redirect created blocked.txt: err=%v", statErr)
	}
}

// A syntactically admitted redirect call targeting an unavailable database
// must fail with typed COMMAND_DATABASE_NAME_UNKNOWN.
func TestDatabaseRedirectUnavailableTargetFailsExecution(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := cachedTaughtCalls()
	contractcheck.FailErr(t, "collect taught calls", err)

	var base DatabaseRedirectExecution
	var spec DatabaseRedirectSpec
	found := false
	for e, s := range sum.DatabaseRedirectSpecs {
		if e.Tool == "command" && !e.AfterLoad && e.VisibleCount == 1 {
			base, spec, found = e, s, true
			break
		}
	}
	if !found {
		t.Fatal("no baseline command redirect cell found in matrix")
	}
	h := newRedirectExecHarness(t, stock.Catalog)
	for _, tc := range []struct {
		name         string
		command      string
		visibleCount int
	}{
		{"missing-name", `sqlite3 -readonly "$db/missing.db" .tables`, 1},
		{"zero-visible-databases", `sqlite3 -readonly "$db/visible.db" .tables`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := base
			probe.Command, probe.ArgsJSON, probe.VisibleCount = tc.command, "", tc.visibleCount
			raw, err := h.invokeRaw(t, probe, spec)
			assertCommandTypedStop(t, raw, err, policycode.CommandDatabaseNameUnknown.String())
		})
	}
}

// A delivered call that gains a tool or deferred capability absent from the
// cell's original frozen authority must fail execution.
func TestDatabaseRedirectAuthorityEscalationFailsExecution(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := cachedTaughtCalls()
	contractcheck.FailErr(t, "collect taught calls", err)
	h := newRedirectExecHarness(t, stock.Catalog)

	var loaderCell DatabaseRedirectExecution
	var loaderSpec DatabaseRedirectSpec
	var missingNeed string
	for e, s := range sum.DatabaseRedirectSpecs {
		if e.Tool != toolreach.LoaderTool {
			continue
		}
		for _, cand := range []string{"web_search", "fetch_url", "python", "task", "write"} {
			if !s.Auth.Plan.Deferred(cand) && !slices.Contains(s.Auth.Offered, cand) {
				loaderCell, loaderSpec, missingNeed = e, s, cand
				break
			}
		}
		if missingNeed != "" {
			break
		}
	}
	if missingNeed == "" {
		t.Fatal("no loader cell with an undeferred capability found in matrix")
	}
	escalatedLoad := loaderCell
	escalatedLoad.Need, escalatedLoad.ArgsJSON = missingNeed, ""
	raw, err := h.invokeRaw(t, escalatedLoad, loaderSpec)
	contractcheck.FailErr(t, "invoke loader for undeferred capability", err)
	var loadRes turnload.RequestToolsResult
	contractcheck.FailErr(t, "decode loader result", json.Unmarshal([]byte(raw), &loadRes))
	if slices.Contains(loadRes.Loaded, missingNeed) {
		t.Fatalf("loader granted undeferred capability %q absent from frozen plan: loaded=%v", missingNeed, loadRes.Loaded)
	}
	if execErr := h.execute(t, escalatedLoad, loaderSpec); !errors.Is(execErr, errLoaderCapabilityNotLoaded) {
		t.Fatalf("escalated loader execution: want %v for %q, got %v", errLoaderCapabilityNotLoaded, missingNeed, execErr)
	}

	var noPyCell DatabaseRedirectExecution
	var noPySpec DatabaseRedirectSpec
	var foundNoPy bool
	for e, s := range sum.DatabaseRedirectSpecs {
		if !slices.Contains(s.Auth.Offered, "python") && !s.Auth.Plan.Deferred("python") {
			noPyCell, noPySpec, foundNoPy = e, s, true
			break
		}
	}
	if !foundNoPy {
		t.Fatal("no cell without python authority found in matrix")
	}
	escalatedTool := noPyCell
	escalatedTool.Tool, escalatedTool.Module, escalatedTool.ArgsJSON, escalatedTool.AfterLoad = "python", "portablepython.help", `{"module":"portablepython.help","args":["sqlite3"]}`, false
	if err := h.execute(t, escalatedTool, noPySpec); !errors.Is(err, errFrozenToolNotOffered) {
		t.Fatalf("unoffered tool python: want %v, got %v", errFrozenToolNotOffered, err)
	}
	// Bypass the harness offer guard and prove the real executor refuses
	// unoffered python under the cell's frozen offered plan.
	if raw, execErr := h.invokeWithOfferCheck(t, escalatedTool, noPySpec, false); execErr == nil {
		t.Fatalf("executor accepted unoffered tool python: raw=%s", raw)
	} else if toolrejection.AsToolReject(execErr) == nil {
		if _, ok := guidance.RefusalFromError(execErr); !ok {
			t.Fatalf("executor returned untyped error for unoffered python: %v", execErr)
		}
	}
}
