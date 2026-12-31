package workflows

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// hostStore is a place the host's condition readers read from, with a way to
// make every read of it fail until restored.
type hostStore struct {
	name    string
	sources vocabulary.Reads
	damage  func(t *testing.T) (restore func())
}

// blockFolder puts a file where a folder is, so nothing under it can be opened.
func blockFolder(dirs ...string) func(*testing.T) func() {
	return func(t *testing.T) func() {
		for _, dir := range dirs {
			testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o755))
			testutil.FailErr(t, "move folder away", os.Rename(dir, dir+".away"))
			testutil.FailErr(t, "block folder", os.WriteFile(dir, nil, 0o600))
		}
		return func() {
			for _, dir := range dirs {
				testutil.FailErr(t, "unblock folder", os.Remove(dir))
				testutil.FailErr(t, "restore folder", os.Rename(dir+".away", dir))
			}
		}
	}
}

// hideTables renames every table of the host's database.
func hideTables(h *wiring.Harness) func(*testing.T) func() {
	return func(t *testing.T) func() {
		ctx := context.WithoutCancel(t.Context())
		tables := tableNames(ctx, t, h)
		// The names in views and references stay as they are, for when the tables return.
		keepNames := func(on string) {
			_, err := h.DB.ExecContext(ctx, `PRAGMA legacy_alter_table=`+on)
			testutil.FailErr(t, "keep names in references", err)
		}
		keepNames("ON")
		rename := func(from, to string) {
			_, err := h.DB.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %q RENAME TO %q`, from, to))
			testutil.FailErr(t, "rename "+from, err)
		}
		for _, name := range tables {
			rename(name, name+"_away")
		}
		return func() {
			for _, name := range tables {
				rename(name+"_away", name)
			}
			keepNames("OFF")
		}
	}
}

func tableNames(ctx context.Context, t *testing.T, h *wiring.Harness) []string {
	t.Helper()
	rows, err := h.DB.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite_%'`)
	testutil.FailErr(t, "list tables", err)
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		testutil.FailErr(t, "read table name", rows.Scan(&name))
		tables = append(tables, name)
	}
	testutil.FailErr(t, "list tables", rows.Err())
	return tables
}

// conditionProbe asks one condition through the registry and through a deny
// rule of each polarity, in the host's rule engine and in a project's rules.
type conditionProbe struct {
	h    *wiring.Harness
	id   string
	deny rules.RuleAction
}

func (p conditionProbe) refuses(t *testing.T, eval rules.EvalContext, holds bool) map[string]bool {
	t.Helper()
	const path = "probe.yaml"
	entry := rules.RuleEntry{ID: "probe", When: map[string]any{p.id: holds}, Then: p.deny}
	engine, err := rules.NewPostureRuleEngine(p.h.Workflows.Rules.Postures, map[string]*rules.RulesConfig{path: {Rules: []rules.RuleEntry{entry}}}, p.h.Workflows.Conditions)
	testutil.FailErr(t, "build rule engine for "+p.id, err)
	eval.PostureRules = []string{path}
	hosted, err := engine.Evaluate(t.Context(), eval)
	refused := map[string]bool{"host rule": err != nil || !hosted.Allowed}

	root, when := t.TempDir(), p.id
	if !holds {
		when = "not " + p.id
	}
	dir := rules.ProjectRulesDir(root)
	testutil.FailErr(t, "create project rules", os.MkdirAll(dir, 0o755))
	testutil.FailErr(t, "write project rule", os.WriteFile(filepath.Join(dir, path), fmt.Appendf(nil, "rules:\n  - when: %q\n    code: PROBE\n", when), 0o600))
	eval.OverlayRootPaths = []string{root}
	project, err := p.h.Workflows.ProjectRules.Evaluate(p.h.Workflows.Conditions, eval)
	refused["project rule"] = err != nil || !project.Allowed
	return refused
}

// A read that fails in the host's own readers never gives a condition an
// answer the intact source would not have given, and never lets a call past a
// deny rule that asks for it either way.
func TestFailedHostReadsNeverAnswerACondition(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithoutCoordinatorLoop())
	dir := h.ProjectDir(t, "condition-reads")
	eval := seedConditionSources(t, h, dir)
	var deny rules.RuleAction
	for _, config := range h.Workflows.BundledRules {
		deny = config.Rules[0].Then
	}

	const files = vocabulary.ReadsBlueprint | vocabulary.ReadsEvidence
	stores := []hostStore{
		{name: "blueprint folder", sources: vocabulary.ReadsBlueprint, damage: blockFolder(filepath.Dir(filepath.Join(dir, eval.BlueprintPath)))},
		{name: "evidence folder", sources: vocabulary.ReadsEvidence, damage: blockFolder(
			filepath.Join(dir, inspector.DefaultEvidenceDir), filepath.Join(h.HostProjectDir(t, testdbseed.DefaultProjectID), inspector.DefaultEvidenceDir))},
		// Whether scanners are on is a setting held in memory.
		{name: "database", sources: vocabulary.AllReads &^ (files | vocabulary.ReadsScannerSettings), damage: hideTables(h)},
	}
	type answer struct {
		held bool
		err  error
	}
	ask := func(id string, leg string) answer {
		at := eval
		at.EvidenceLegID = leg
		held, err := h.Workflows.Conditions.Evaluate(id, at.EvalContext)
		return answer{held, err}
	}
	declared := declaredConditions(h.Workflows.Conditions)
	legs := []string{"", "leg"}
	intact := map[string]answer{}
	for _, ids := range declared {
		for _, id := range ids {
			for _, leg := range legs {
				intact[id+"\x00"+leg] = ask(id, leg)
			}
		}
	}
	for _, store := range stores {
		t.Run(store.name, func(t *testing.T) {
			defer store.damage(t)()
			for declaration, ids := range declared {
				if vocabulary.PropertiesOf(declaration).Reads&store.sources == 0 {
					continue
				}
				failed := false
				for _, id := range ids {
					for _, leg := range legs {
						was, now := intact[id+"\x00"+leg], ask(id, leg)
						failed = failed || now.err != nil
						if now.err == nil && (was.err != nil || was.held != now.held) || now.err != nil && now.held {
							t.Errorf("%s (leg %q) = %v, %v without the %s, was %v, %v", id, leg, now.held, now.err, store.name, was.held, was.err)
						}
						if vocabulary.IsHostOnlyCondition(id) {
							continue
						}
						at := eval
						at.EvidenceLegID = leg
						for _, holds := range []bool{true, false} {
							for rule, refused := range (conditionProbe{h: h, id: id, deny: deny}).refuses(t, at, holds) {
								if want := now.err != nil || now.held == holds; refused != want {
									t.Errorf("%s on %s being %v refused = %v without the %s, want %v", rule, id, holds, refused, store.name, want)
								}
							}
						}
					}
				}
				if !failed {
					t.Errorf("%s never reports the failed read of the %s it declares", declaration, store.name)
				}
			}
		})
	}
}

// While the run cannot be read, no guard that asks about its phase lets a
// completion or a dispatch through.
func TestUnreadableRunOpensNoGuard(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithoutCoordinatorLoop())
	eval := seedConditionSources(t, h, h.ProjectDir(t, "guard-reads"))
	sess, err := store.NewSQL(h.DB).Sessions.Get(t.Context(), eval.SessionID)
	testutil.FailErr(t, "read session", err)
	guards := h.Sessions.Manager.Coordinator.Guards
	draft := guidance.ParseCloseoutDraft("Done.", citationmd.Options{})
	const surface = "implement_investigate"
	finishes := map[string]func() (*guidance.Refusal, bool){
		"review verdict": func() (*guidance.Refusal, bool) { return guards.MissingVerdict(eval.Ctx, sess, true, true) },
		"report phase": func() (*guidance.Refusal, bool) {
			return guards.BeforeReportPhase(eval.Ctx, sess, draft, surface, true)
		},
		"verification": func() (*guidance.Refusal, bool) {
			return guards.SourceEvidence(eval.Ctx, sess, nil, surface, true)
		},
		"open gates": func() (*guidance.Refusal, bool) { return guards.OpenGates(eval.Ctx, sess, true, true) },
	}
	require := func(readable bool) {
		t.Helper()
		for name, finish := range finishes {
			refusal, blocked := finish()
			if stopped := blocked && errors.Is(refusal, guidance.ErrCloseoutStopped); stopped == readable {
				t.Errorf("%s stopped the closeout = %v with a readable run %v: %v", name, stopped, readable, refusal)
			}
		}
		err := workeradmission.ObserveTaskDispatch(eval.Ctx, guards.WorkerAdmission(), sess, workeradmission.TaskIdentity{}, oartest.ToolCallContext("task", nil))
		if (err == nil) != readable {
			t.Errorf("task dispatch = %v with a readable run %v", err, readable)
		}
	}
	require(true)
	restore := hideTables(h)(t)
	require(false)
	restore()
	require(true)
}

// declaredConditions lists every registered condition that reads a source, and
// each family once per argument.
func declaredConditions(registry *conditions.ConditionRegistry) map[string][]string {
	arguments := []string{"closeout", scan.WorkflowObligationKind, "review"}
	for _, gate := range evidence.AllGateTypes() {
		arguments = append(arguments, string(gate))
	}
	declared := map[string][]string{}
	for _, entry := range vocabulary.ExportCatalog() {
		if vocabulary.PropertiesOf(entry.ID).Reads == 0 {
			continue
		}
		if entry.Parameterized {
			prefix := strings.TrimSuffix(entry.ID, "*")
			if !registry.Has(prefix + "x") {
				continue
			}
			for _, argument := range arguments {
				declared[entry.ID] = append(declared[entry.ID], prefix+argument)
			}
			continue
		}
		if registry.Has(entry.ID) {
			declared[entry.ID] = []string{entry.ID}
		}
	}
	return declared
}

// seedConditionSources gives a session a plan, a run whose phase waits on a
// scan, that phase's report, and a landed change with its finished scan, so that every condition
// goes as far as the source it reads.
func seedConditionSources(t *testing.T, h *wiring.Harness, dir string) rules.EvalContext {
	t.Helper()
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureVet}, dir)
	testutil.FailErr(t, "create session", err)
	const blueprint = "plans/reads.md"
	testutil.FailErr(t, "create blueprint folder", os.MkdirAll(filepath.Join(dir, filepath.Dir(blueprint)), 0o755))
	testutil.FailErr(t, "write blueprint", os.WriteFile(filepath.Join(dir, blueprint), []byte(conditionstest.PlanWithTasks), 0o600))

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: "security-survey", WorkflowVersion: "2.0.1", Request: "Review the project"})
	testutil.FailErr(t, "start a run that waits on a scan", err)

	now := timelayout.Format(time.Now().UTC())
	testdbseed.InsertChildSession(t, h.DB, "reads-child", sess.ID)
	_, err = h.DB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, workspace_path, parent_session_id, child_session_id, agent_type, prompt, brief, execution_target, status, created_at)
		VALUES ('reads-job', ?, ?, ?, 'reads-child', 'implementer', 'fixture', 'fixture', 'local', 'complete', ?)`, testdbseed.DefaultProjectID, dir, sess.ID, now)
	testutil.FailErr(t, "insert worker job", err)
	testutil.FailErr(t, "insert scan", scan.NewSQLStore(h.DB).Runs.Insert(ctx, api.CodeScan{
		ScanSource: api.ScanSource{SourceSnapshotID: "reads"},
		ID:         "reads-scan", CanonicalPath: dir, SessionID: sess.ID, Categories: []api.ScanCategory{api.ScanCategorySecurity},
		Status: api.CodeScanStatusComplete, CreatedAt: time.Now().UTC(), DelegationID: "reads", Trigger: api.ScanTriggerManual,
	}, nil, ""))
	_, err = h.DB.ExecContext(ctx, `INSERT INTO landed_changes (id, worker_job_id, canonical_path, scan_required, scan_id, created_at) VALUES ('reads-landed', 'reads-job', ?, 1, 'reads-scan', ?)`, dir, now)
	testutil.FailErr(t, "insert landed change", err)

	testutil.FailErr(t, "deliver the phase's report", h.Store.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport,
		Content: "Reviewed.", CreatedAt: time.Now().UTC(), WorkflowRunID: run.ID, Visibility: api.MessageVisibilityTranscript,
		CompletionReport: &api.CompletionReportMeta{Scope: api.CompletionReportScopePhase, Phase: run.CurrentPhase},
	}))

	return rules.EvalContext{EvalContext: conditions.EvalContext{
		Ctx: context.WithoutCancel(ctx), SessionID: sess.ID, SessionPosture: sess.Posture, ProjectID: run.ProjectID, ProjectDir: dir,
		BlueprintPath: blueprint, WorkflowRunID: run.ID, Phase: run.CurrentPhase, PhaseDeclaresHumanApproval: true,
		Vars: map[string]any{
			"child_run":      map[string]any{"id": "reads-child-run"},
			"human_approval": map[string]any{"active": true, "issued": true, "blueprint_path": blueprint, "blueprint_hash": "earlier"},
			"gates":          map[string]any{"human_approval": true},
			"worker_cycle":   map[string]any{"evaluating": true, "summary_status": string(api.WorkerStatusComplete)},
		},
	}}
}
