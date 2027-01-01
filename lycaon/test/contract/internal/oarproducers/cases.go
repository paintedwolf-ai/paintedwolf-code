package oarproducers

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/casegen"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/independence"
)

// Recipients a generated occurrence is delivered to, named as the ledger's
// occurrence partition names them. policyfacts.FillSessionFacts leaves a
// worker leg's session_role empty, so policyfacts occurrences of worker
// sessions are unscoped, like block-plane occurrences without a session.
const (
	RecipientCoordinator = "coordinator"
	RecipientWorker      = "worker"
	RecipientUnscoped    = "unscoped"
)

type entryKind int

const (
	entryRejected entryKind = iota
	entryBlock
	entryAfterTool
	entryCredential
	entryPublication
)

// caseEntry is the production hook that delivers an anchor's occurrences and
// the recipients its production callers reach.
type caseEntry struct {
	kind       entryKind
	recipients []string
	tool       string
}

// caseEntries maps each anchor to its producer: tool.rejected through the
// block plane, a turn checkpoint through policyfacts.Service.Block, tool
// results through AfterTool. Recipients follow toolvocab's anchor audience
// and the hook callers: coordinator checkpoints have coordinator sessions;
// the block plane names a worker leg worker and runs without a session too;
// policyfacts leaves a worker leg unscoped; worker summaries are evaluated
// with the worker role (workercompletion.EvaluateWorkerSummary).
var caseEntries = map[string]caseEntry{
	oar.AnchorToolRejected:             {entryRejected, []string{RecipientCoordinator, RecipientWorker, RecipientUnscoped}, "command"},
	oar.AnchorToolPost:                 {entryAfterTool, []string{RecipientCoordinator, RecipientUnscoped}, "command"},
	oar.AnchorReferencePublication:     {entryPublication, []string{RecipientCoordinator, RecipientUnscoped}, "python"},
	oar.AnchorCredentialAssignment:     {entryCredential, []string{RecipientCoordinator, RecipientUnscoped}, "write"},
	oar.AnchorSessionPreInvoke:         {entryBlock, []string{RecipientCoordinator, RecipientUnscoped}, "task"},
	oar.AnchorCoordinatorPreInvoke:     {entryBlock, []string{RecipientCoordinator}, "command"},
	oar.AnchorCoordinatorCloseoutCheck: {entryBlock, []string{RecipientCoordinator}, ""},
	oar.AnchorCoordinatorMidTurnNote:   {entryBlock, []string{RecipientCoordinator}, ""},
	oar.AnchorCoordinatorPostTurn:      {entryBlock, []string{RecipientCoordinator}, ""},
	oar.AnchorWorkerReportCheck:        {entryBlock, []string{RecipientWorker, RecipientUnscoped}, "complete_leg"},
}

// surfaceDependentFacts lists every fact whose runtime value depends on
// gc.Session.Surface (directly or derived via surfacecatalog.ExecutionMode).
// Case selection, knob generation, and rejected-rule cell deduplication all
// share this single dependency decision.
var surfaceDependentFacts = []string{
	oar.KeySurface.Name,
	oar.KeySurfaceExecutionMode.Name,
}

func isSurfaceDependentFact(name string) bool {
	return slices.Contains(surfaceDependentFacts, name)
}

func dependsOnSurface(refs map[string]bool) bool {
	for _, name := range surfaceDependentFacts {
		if refs[name] {
			return true
		}
	}
	return false
}

// Each refusal kind produces one consistent set of recovery facts.
var systemFacts = []string{
	"paintedwolf.system_refusal_kind", "paintedwolf.refused_by_file_permissions", "paintedwolf.refused_by_system_protection",
}

// producerFacts are facts the producer itself establishes from the session,
// the invocation, the rejection (GuardContext.DeriveToolClassFacts derives
// the tool classes) or the doom-loop counts; they move only through the cell,
// tool, code and doom inputs. Surface-dependent facts are governed by
// surfaceDependentFacts above.
var producerFacts = map[string]bool{
	"paintedwolf.operation": true, "paintedwolf.rejection_code": true, "paintedwolf.session_role": true,
	"paintedwolf.session_mode": true, "paintedwolf.session_posture": true,
	"paintedwolf.worker_leg": true, "paintedwolf.anchor": true, "paintedwolf.tool_profile": true,
	"paintedwolf.principal": true, "paintedwolf.principal_roles": true, "paintedwolf.credential_decisions": true,
	"paintedwolf.native_operation": true,
	"paintedwolf.tool_is_task":     true, "paintedwolf.tool_is_state": true, "paintedwolf.tool_is_delegation": true,
	"paintedwolf.tool_payload_chunkable": true,
	"paintedwolf.repeat_count":           true, "paintedwolf.repeated_rejection_code": true, "paintedwolf.deferred_unactivated": true,
}

// DoomFacts are published only by policyfacts: the repeat counts by
// loopguard.ObserveDoomLoopRepeat inside FormatDoomLoopReject, and the
// unloaded deferred tools by ObserveDeferredUnactivated.
var DoomFacts = []string{"paintedwolf.repeat_count", "paintedwolf.repeated_rejection_code", "paintedwolf.deferred_unactivated"}

// fruitlessSearchFact counts the searches for one question that found nothing.
const fruitlessSearchFact = "paintedwolf.fruitless_search_run"

// confineFacts are the execution facts ObserveConfine publishes from a
// confined invocation's observation.
var confineFacts = []string{
	"paintedwolf.network_mode", "paintedwolf.denial_subject", "paintedwolf.confine_signals",
	"paintedwolf.failed_stages", "paintedwolf.process_running",
	"paintedwolf.refused_failed_commands", "paintedwolf.refused_failed_operations",
	"paintedwolf.refused_stopped_commands", "paintedwolf.refused_stopped_operations", "paintedwolf.sandbox_advice_applies",
	"paintedwolf.refused_credential_store_paths", "paintedwolf.refused_socket_paths",
	"paintedwolf.own_socket_reference_available", "paintedwolf.refused_own_socket_paths",
	"paintedwolf.refused_connect_ports", "paintedwolf.refused_listen_ports", "paintedwolf.refused_listen_any_port",
	"paintedwolf.refused_signals", "paintedwolf.refused_nested_sandbox_processes",
	"paintedwolf.unsandboxed_refusals", "paintedwolf.refused_terminal_write_paths",
	"paintedwolf.refused_recovery_paths", "paintedwolf.refused_rule_paths", "paintedwolf.refused_path_rules",
	"paintedwolf.refused_project_rule", "paintedwolf.refused_project_rule_file", "paintedwolf.refused_project_rule_message",
	"paintedwolf.refused_project_folders", "paintedwolf.made_project_folders", "paintedwolf.unfinished_clones",
	"paintedwolf.refused_write_paths", "paintedwolf.ordinary_write_paths", "paintedwolf.refused_terminal_read_paths",
	"paintedwolf.refused_read_paths", "paintedwolf.refused_write_grants", "paintedwolf.ordinary_write_grants",
	"paintedwolf.refused_read_grants", "paintedwolf.refused_multiple_read_grants",
	"paintedwolf.refused_capability_families",
	"paintedwolf.git_transport_cause", "paintedwolf.git_transport_outside_sandbox",
	"paintedwolf.ssh_failure_cause", "paintedwolf.ssh_failure_outside_sandbox", "paintedwolf.ssh_agent_socket",
	"paintedwolf.approved_write_paths", "paintedwolf.approved_read_paths",
	"paintedwolf.declined_write_paths", "paintedwolf.declined_read_paths",
}

// refusedProgramEnds are the ways a program that the sandbox refused something
// can have ended so that its command reports it.
var refusedProgramEnds = []any{"", "failed", "stopped"}

// endRefusedProgram puts what obs was refused to one program that ended so.
func endRefusedProgram(obs *confine.Observation, end string) {
	programs := confine.RefusedPrograms{{Program: "run", Commands: []string{"run"}, Refusals: obs.Refusals}}
	switch end {
	case "failed":
		obs.FailedStages, obs.RefusedFailed = []string{"run"}, programs
	case "stopped":
		obs.RefusedStopped = programs
	}
}

// runningJob is the session job of an invocation observed while it runs.
const runningJob = "cmd-1"

// settledFacts are published with and without a sandbox.
var settledFacts = []string{
	"paintedwolf.settled_processes", "paintedwolf.settled_programs", "paintedwolf.settled_sandboxed", "paintedwolf.settled_unsandboxed",
	"paintedwolf.settled_at_end", "paintedwolf.settled_at_stop", "paintedwolf.settled_at_time_limit",
}

// SettledStates crosses what the host ended: nothing, or named or unnamed programs
// of a sandboxed or an unsandboxed command, by each way the command could end. An
// unsandboxed command that ended by itself keeps what it started. The last state is
// a program whose commands differ in both.
func SettledStates() []confine.Settled {
	states := []confine.Settled{{}}
	for _, ended := range []osprocess.Ended{{Count: 1}, {Count: 1, Names: []string{"colima"}}, {Count: 3, Names: []string{"node", "esbuild"}}} {
		for _, by := range []confine.Settled{
			{Sandboxed: true, AtEnd: true}, {Sandboxed: true, AtStop: true}, {Sandboxed: true, AtTimeLimit: true},
			{Unsandboxed: true, AtStop: true}, {Unsandboxed: true, AtTimeLimit: true},
		} {
			by.Ended = ended
			states = append(states, by)
		}
	}
	return append(states, confine.Settled{
		Ended: osprocess.Ended{Count: 2, Names: []string{"node", "colima"}}, Sandboxed: true, Unsandboxed: true, AtEnd: true, AtStop: true,
	})
}

func settledValues() []any {
	var values []any
	for _, state := range SettledStates() {
		values = append(values, state)
	}
	return values
}

// ConfineFacts lists the facts ObserveConfine publishes only for a confined
// invocation.
func ConfineFacts() []string { return slices.Clone(confineFacts) }

// sandboxRefusalSets are kernel refusal observations, one per recovery the
// post-invoke rules distinguish.
var sandboxRefusalSets = [][]confine.SandboxRefusal{
	{{Operation: "file-write-create", Target: "/opt/x", Process: "touch", Count: 1, Recovery: confine.RecoverWriteRoot, Grant: "/opt", Layer: confine.FloorOutsideWriteRoots}},
	{{Operation: "file-read-data", Target: "/opt/r", Process: "cat", Count: 1, Recovery: confine.RecoverReadPath, Grant: "/opt", Layer: confine.FloorReadConfigured}},
	{{Operation: "file-read-data", Target: "/home/u/.ssh/id_rsa", Process: "cat", Count: 1, Recovery: confine.RecoverCredentialStore, Grant: "/home/u/.ssh/id_rsa", Layer: confine.FloorReadCredentialStore}},
	{{Operation: "host-service", Target: "docker", Process: "docker", Count: 1, Recovery: confine.RecoverHostExecution}},
	{{Operation: "forbidden-sandbox-reinit", Target: "", Process: "Helper", Count: 1, Recovery: confine.RecoverNestedSandbox}},
	{{Operation: "net-connect", Target: "remote:127.0.0.1:5432", Process: "nc", Count: 1, Recovery: confine.RecoverOutboundPort}},
	{{Operation: "net-bind", Target: "local:127.0.0.1:8080", Process: "node", Count: 1, Recovery: confine.RecoverLocalListen}},
	{{Operation: "net-bind", Target: "local:127.0.0.1:0", Process: "node", Count: 1, Recovery: confine.RecoverLocalListen}},
	{{Operation: "signal", Target: "SIGTERM", Process: "kill", Count: 1, Recovery: confine.RecoverProcessControl}},
	{{Operation: "unix-connect", Target: "/var/run/docker.sock", Process: "socat", Count: 1, Recovery: confine.RecoverSocketPath, Grant: "/var/run/docker.sock"}},
	{{Operation: "network-outbound", Target: "/tmp/scratch/own.sock", Process: "nc", Count: 1, Recovery: confine.RecoverSocketPath, Grant: "/tmp/scratch/own.sock", OwnSocketReferenceAvailable: true, OwnSocketReference: "{{paintedwolf-socket:/tmp/scratch/own.sock}}"}},
	{
		{Operation: "file-write-create", Target: "/opt/x", Process: "touch", Count: 1, Recovery: confine.RecoverWriteRoot, Grant: "/opt", Layer: confine.FloorOutsideWriteRoots},
		{Operation: "file-read-data", Target: "/opt/r", Process: "cat", Count: 1, Recovery: confine.RecoverReadPath, Grant: "/opt", Layer: confine.FloorReadConfigured},
	},
	{{Operation: "file-read-data", Target: "/etc/pw-ctrl", Process: "cat", Count: 1, Recovery: confine.RecoverNone, Layer: confine.FloorReadControlPlane}},
}

// generatedRefusalSets add the control-plane write refusal, whose path is
// terminal, and the refusals with texts of their own to the matrix's refusal observations.
var generatedRefusalSets = append(slices.Clone(sandboxRefusalSets),
	[]confine.SandboxRefusal{{Operation: "file-write-data", Target: "/state/approvals.yaml", Process: "tee", Count: 1, Recovery: confine.RecoverNone, Layer: confine.FloorControlPlane}},
	[]confine.SandboxRefusal{{Operation: "file-write-data", Target: "/work/project/.paintedwolf/recovery/copy", Process: "tee", Count: 1, Recovery: confine.RecoverNone, Layer: confine.FloorRecoveryStore}},
	[]confine.SandboxRefusal{{Operation: "file-read-data", Target: "/work/project/notes/private.txt", Process: "cat", Count: 1, Recovery: confine.RecoverNone, Layer: confine.FloorPathRule, PathRule: "notes"}},
	[]confine.SandboxRefusal{{Operation: "file-write-data", Target: "/work/project/notes/private.txt", Process: "tee", Count: 1, Recovery: confine.RecoverNone, Layer: confine.FloorPathRule, PathRule: "notes"}},
	[]confine.SandboxRefusal{{Operation: "file-write-data", Target: "/work/project/main.go", Process: "tee", Count: 1, Recovery: confine.RecoverNone, Layer: confine.FloorProjectRule, PathRule: "PROJECT_DENY_WRITE",
		ProjectRule: &pathrule.Rule{Named: "PROJECT_DENY_WRITE", Message: "This project is read-only.", File: "/work/project/.paintedwolf/rules/house.yaml"}}},
	[]confine.SandboxRefusal{{Operation: "file-read-data", Target: "/work/project/asked.txt", Process: "cat", Count: 1, Recovery: confine.RecoverReadPath, Grant: "/work/project/asked.txt", Layer: confine.FloorPathRuleRead, PathRule: "asked.txt"}},
	[]confine.SandboxRefusal{{Operation: "file-write-data", Target: "/work/project/asked.txt", Process: "tee", Count: 1, Recovery: confine.RecoverWriteRoot, Grant: "/work/project/asked.txt", Layer: confine.FloorPathRuleWrite, PathRule: "asked.txt"}},
	[]confine.SandboxRefusal{{Operation: "file-write-create", Target: "/work/project/.agents", Process: "ln", Count: 1, Recovery: confine.RecoverNone, ProjectFolder: &confine.ProjectFolderRefusal{}}},
	[]confine.SandboxRefusal{{Operation: "file-write-create", Target: "/work/project/.agents", Process: "mkdir", Count: 1, Recovery: confine.RecoverNone, CreatesDirectory: true, ProjectFolder: &confine.ProjectFolderRefusal{Made: []string{"/work/project/.agents"}}}},
	[]confine.SandboxRefusal{{Operation: "file-write-create", Target: "/work/project/.agents", Process: "git", Count: 1, Recovery: confine.RecoverNone, CreatesDirectory: true, ProjectFolder: &confine.ProjectFolderRefusal{Made: []string{"/work/project/.agents"}, UnfinishedClone: "/work/project"}}},
)

// AccessReviewSets are the outcomes a review of refused paths can produce:
// every mix of approved, declined, and still-pending read and write paths,
// with and without direction.
var AccessReviewSets = func() [][]confine.AccessReview {
	answers := []confine.AccessReviewAnswer{"", confine.AccessApproved, confine.AccessDeclined, confine.AccessPending}
	var out [][]confine.AccessReview
	for _, write := range answers {
		for _, read := range answers {
			for _, guidance := range []string{"", "Use the project folder."} {
				if guidance != "" && write != confine.AccessDeclined && read != confine.AccessDeclined {
					continue
				}
				var set []confine.AccessReview
				for _, review := range []confine.AccessReview{
					{Access: confine.AccessWrite, Path: "/opt/x", Answer: write},
					{Access: confine.AccessRead, Path: "/opt/r", Answer: read},
				} {
					if review.Answer == "" {
						continue
					}
					if review.Answer == confine.AccessDeclined {
						review.Guidance = guidance
					}
					set = append(set, review)
				}
				out = append(out, set)
			}
		}
	}
	return out
}()

// LeftOutFacts are the results of calls that leave out files which take an
// answer of their own, or files of path rules, which the result names elsewhere:
// how many the first are and what holds them, whether a history lacks commits
// for them, and whether a copy is incomplete.
func LeftOutFacts() []guidance.ToolResultFacts {
	var out []guidance.ToolResultFacts
	for _, held := range []struct {
		count     int
		locations []string
	}{{0, []string{}}, {2, []string{}}, {2, []string{"A credential file"}}} {
		for _, commits := range []int{0, 3} {
			for _, copies := range []bool{false, true} {
				if held.count == 0 && commits == 0 && !copies {
					continue
				}
				out = append(out, guidance.ToolResultFacts{}.WithFeedback(policycode.FilesLeftOut, map[string]any{
					"left_out_count": held.count, "left_out_locations": held.locations,
					"left_out_commits": commits, "copy_lacks_files": copies,
				}, nil))
			}
		}
	}
	return out
}

// anyRefusal stands for a refusal no rule of its own reads the kind of.
var anyRefusal = []confine.SandboxRefusal{{Operation: "system-info", Target: "net.link.addr", Process: "run", Count: 1, Recovery: confine.RecoverNone}}

// credentialValues are assigned literals whose secretmint measurements
// differ in length, word count, character runs and listing.
var credentialValues = []string{
	"alpha_bravo_charlie_delta_123456",
	"password1",
	"Zq8vN2kL5mX9pR4tW7yB",
	"aaaaaaaaaaaaaaaaaaaaaaaa",
	"correct-horse-battery-staple-9",
	"kX7mQ2pL9vR4",
	"alpha_bravo_charlie_x",
	"Q7xZ2mK9pL4vN8rT",
	"zebra_quartz_violet_mango",
	"0123456789abcdefABCDEF",
	"ab_cd_ef_gh",
	"ab_cd_ef_ghijklmn",
	"ab_cd_ef_ghijklmnopqr",
	"alpha.bravo.charlie.delta",
	"ab.cd.ef.gh",
	"Alpha.Bravo.Charlie.Delta",
	"Ab.Cd.Ef.Gh",
	"k1-k2-k3-k4-k5",
	"Xq7Lm2Pz9Kd4Rt8Vw3Nb_alpha_bravo_charlie",
	"1234qwerasdfzxcv",
	"q1w2e3r4t5y6u7i8o9p0",
}

// CaseProducer runs generated occurrences through the production hook
// producers the harness wires, one fresh session per case, and keeps every
// guard evaluation the production evaluator recorded.
type CaseProducer struct {
	h            *Harness
	env          *oarcore.Environment
	modeSurfaces []string
	cells        map[string][]AuthCell
	partition    func(*oar.GuardContext) string
	rules        map[string]*oar.Rule
	altCodes     []string
	fields       map[string]*factField
	observed     map[string]*hoststate.ObservedCondition
	runs         int
	compiled     map[string]*oarcore.Rule
	shadows      map[string]shadowResult
	worktree     worktreeFixture
	// stock is the harness over the catalog the ledger judges; h is the one
	// the current case runs on.
	stock    *Harness
	disabled func(units []string) (*Harness, error)
	without  map[string]*Harness

	// sshCauses is every declared SSH failure cause other than none.
	sshCauses     []confine.SSHFailureCause
	outsideRoutes []any
	systemKinds   []any
}

// SetDisabledCatalog supplies harnesses over the catalog with policy units
// disabled, for cases a disableable earlier rule hides on the stock catalog.
func (p *CaseProducer) SetDisabledCatalog(build func(units []string) (*Harness, error)) {
	p.disabled = build
}

// Close removes the worktree fixture repository.
func (p *CaseProducer) Close() {
	if p.worktree.dir != "" {
		_ = os.RemoveAll(p.worktree.dir)
	}
}

// NewCaseProducer draws each recipient's states from cells: the first
// coordinator and worker cells offering command are the baselines.
func NewCaseProducer(h *Harness, cells []AuthCell, partition func(*oar.GuardContext) string) (*CaseProducer, error) {
	env, err := oar.InstalledEngineDeclaration().Environment()
	if err != nil {
		return nil, err
	}
	p := &CaseProducer{
		h: h, env: env, partition: partition, cells: map[string][]AuthCell{},
		rules: map[string]*oar.Rule{}, fields: map[string]*factField{}, observed: map[string]*hoststate.ObservedCondition{},
		compiled: map[string]*oarcore.Rule{}, shadows: map[string]shadowResult{},
		stock: h, without: map[string]*Harness{},
	}
	for _, role := range []string{RecipientCoordinator, RecipientWorker} {
		p.cells[role] = recipientCells(cells, role)
		if len(p.cells[role]) == 0 {
			return nil, fmt.Errorf("no %s cell to generate cases from", role)
		}
	}
	// Preserve one active catalog surface per declared execution mode before
	// bounding the recipient sample. Session state supplies gc.Session.Surface,
	// never a directly injected execution mode.
	seenModes := map[string]bool{}
	for _, cell := range cells {
		if cell.Role != RecipientCoordinator || !surfacecatalog.Declares(cell.SurfaceID) {
			continue
		}
		mode := surfacecatalog.ExecutionMode(cell.SurfaceID)
		if mode != "" && !seenModes[mode] {
			seenModes[mode] = true
			p.modeSurfaces = append(p.modeSurfaces, cell.SurfaceID)
		}
	}
	p.cells[RecipientUnscoped] = p.cells[RecipientWorker]
	sshCauses, err := enumvalues.Of[confine.SSHFailureCause]()
	if err != nil {
		return nil, err
	}
	p.sshCauses = slices.DeleteFunc(sshCauses, func(c confine.SSHFailureCause) bool { return c == confine.SSHFailureNone })
	kinds, err := enumvalues.Of[osrefusal.Kind]()
	if err != nil {
		return nil, err
	}
	for _, kind := range kinds {
		p.systemKinds = append(p.systemKinds, kind)
	}
	routes, err := enumvalues.Of[oar.PythonOutsideReadRoute]()
	if err != nil {
		return nil, err
	}
	p.outsideRoutes = []any{oar.PythonOutsideReadRoute("")}
	for _, route := range routes {
		p.outsideRoutes = append(p.outsideRoutes, route)
	}
	p.outsideRoutes = append(p.outsideRoutes, oar.PythonOutsideReadRoute("invalid"))
	for _, r := range h.Rules.All() {
		if r != nil {
			p.rules[r.Qualified()] = r
		}
	}
	// The pipeline evaluates an anchor's rules in this order and the first
	// block stops it, so alternative codes come from the last rules evaluated.
	var rejected []*oar.Rule
	for _, r := range h.Rules.OnAnchor(oar.AnchorToolRejected) {
		if len(oarcore.ConjunctValues(r.When, "paintedwolf.rejection_code")) > 0 {
			rejected = append(rejected, r)
		}
	}
	if len(rejected) < 2 {
		return nil, fmt.Errorf("fewer than two tool.rejected rules name a rejection code")
	}
	for _, r := range rejected[len(rejected)-2:] {
		p.altCodes = append(p.altCodes, oarcore.ConjunctValues(r.When, "paintedwolf.rejection_code")[0])
	}
	return p, nil
}

// recipientCells keeps one cell per distinct mode, posture, surface and
// profile of role, those offering command first, then the boundary request
// shapes, at most twelve.
func recipientCells(cells []AuthCell, role string) []AuthCell {
	var out []AuthCell
	seen := map[string]bool{}
	for _, pass := range []struct{ command, boundary bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		for _, c := range cells {
			if c.Role != role || c.IsBoundary != pass.boundary || slices.Contains(c.Auth.Offered, "command") != pass.command {
				continue
			}
			key := fmt.Sprintf("%s|%s|%s|%s|%s", c.Mode, c.Posture, c.SurfaceID, c.ProfileID, c.Auth.Digest)
			if seen[key] || len(out) == 12 || (pass.boundary && len(out) == 0) {
				continue
			}
			seen[key] = true
			if role == RecipientWorker {
				// A worker session has no coordinator turn surface.
				c.SurfaceID = ""
			}
			out = append(out, c)
		}
	}
	return out
}

func (p *CaseProducer) ruleOf(site string) (*oar.Rule, string) {
	id, branch, ok := strings.Cut(site, "#")
	if !ok {
		return nil, ""
	}
	r := p.rules[id]
	if r == nil {
		return nil, ""
	}
	return r, guardSources(r)[branch]
}

// guardSources maps each guarded branch of r to its condition source, named
// as RuleConditionSites names them.
func guardSources(r *oar.Rule) map[string]string {
	out := map[string]string{"when": r.When}
	var walk func(prefix string, list []oar.NextStep)
	walk = func(prefix string, list []oar.NextStep) {
		for i, st := range list {
			path := fmt.Sprintf("%s[%d]", prefix, i)
			if strings.TrimSpace(st.When) != "" {
				out[path+".when"] = st.When
			}
			walk(path+".or", st.Or)
		}
	}
	if r.NextSteps != nil {
		walk("steps", r.NextSteps.Steps)
	}
	return out
}

// literals lists the string literals source compares fact with.
func literals(fact string, sources ...string) []string {
	var out []string
	for _, src := range sources {
		cmps, _ := oarcore.ConditionFactComparisons(src)
		for _, c := range cmps {
			if c.Fact == fact && !slices.Contains(out, c.Value) {
				out = append(out, c.Value)
			}
		}
	}
	return out
}

func (p *CaseProducer) references(sources ...string) []string {
	var out []string
	for _, src := range sources {
		refs, _ := oarcore.ConditionReferences(src)
		for _, r := range refs {
			if _, ok := p.env.Facts[r]; ok && !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Knobs lists the producer inputs that can move site's facts on recipient:
// the invoked tool, the recipient's state, and each typed fact the guard or
// its rule's condition reads, through the input the anchor's producer takes.
func (p *CaseProducer) Knobs(site, recipient string) []casegen.Knob {
	rule, src := p.ruleOf(site)
	if rule == nil {
		return nil
	}
	entry, ok := caseEntries[rule.Anchor]
	if !ok || !slices.Contains(entry.recipients, recipient) {
		return nil
	}
	sources := []string{src, rule.When}
	knobs := []casegen.Knob{p.toolKnob(rule, entry.tool, sources), p.cellKnob(recipient)}
	if shadowers := p.Shadowers(site); len(shadowers) > 0 && p.disabled != nil {
		// Cases start on the catalog without the rules that would hide them.
		knobs = append([]casegen.Knob{{
			Name: "catalog", Facts: []string{casegen.AnyFact}, Values: []any{shadowers, []string(nil)},
			Labels: []string{"without " + strings.Join(shadowers, " "), "stock"},
		}}, knobs...)
	}
	// Only a coordinator turn records a turn surface.
	if recipient == RecipientCoordinator {
		knobs = append(knobs, p.surfaceKnob(sources))
	}
	knobs = append(knobs, modeKnob(p.cells[recipient][0].Mode))
	if reads(sources, systemFacts...) {
		knobs = append(knobs, casegen.Knob{Name: "system_kind", Facts: systemFacts, Values: p.systemKinds})
	}
	switch entry.kind {
	case entryRejected:
		if recipient == RecipientUnscoped {
			// An unscoped block-plane occurrence has no session; a worker leg's
			// doom-loop check through policyfacts is unscoped too.
			knobs = append([]casegen.Knob{{Name: "session", Facts: []string{casegen.AnyFact}, Values: []any{false, true}, Labels: []string{"", "worker"}}}, knobs...)
		}
		knobs = append(knobs, p.codeKnob(rule, sources))
		knobs = append(knobs,
			casegen.Knob{Name: "doom.count", Facts: []string{"paintedwolf.repeat_count", "paintedwolf.count", "paintedwolf.deferred_unactivated"}, Values: []any{0, 1, 9}},
			casegen.Knob{Name: "doom.code", Facts: []string{"paintedwolf.repeated_rejection_code"}, Values: []any{"", "TOOL_ARGS_INVALID"}},
		)
		sample := defaultOccurrenceSample(rule)
		for _, f := range p.references(sources...) {
			if k, ok := p.factKnob("data.", f, sources, sample[strings.TrimPrefix(f, "paintedwolf.")]); ok {
				knobs = append(knobs, k)
			}
		}
	case entryBlock:
		for _, f := range p.references(sources...) {
			prefix := "data."
			if p.field(f) != nil {
				prefix = "gc."
			}
			if k, ok := p.factKnob(prefix, f, sources, nil); ok {
				knobs = append(knobs, k)
			}
		}
	case entryAfterTool:
		knobs = append(knobs, confineKnobs(sources, p.sshCauses)...)
		knobs = append(knobs,
			casegen.Knob{Name: "check_unverifiable", Facts: []string{"paintedwolf.check_unverifiable"}, Values: []any{false, true}},
			casegen.Knob{Name: "fruitless_searches", Facts: []string{fruitlessSearchFact}, Values: []any{0, 3}},
			casegen.Knob{Name: "count", Facts: []string{"paintedwolf.repeat_count", casegen.AnyFact}, Values: []any{1, 4, 9}},
			casegen.Knob{
				Name: "worktree", Facts: []string{"paintedwolf.worktree_stale_paths", "paintedwolf.worktree_leftover_paths", "paintedwolf.worktree_conflict_paths"},
				Values: []any{"", worktreeStale, worktreeLeftover, worktreeConflict}, Labels: []string{"none"},
			},
			casegen.Knob{
				Name: "args", Facts: []string{"tool_args", "paintedwolf.handle", "paintedwolf.query"},
				Values: []any{map[string]any{"command": "run"}, map[string]any{"handle": "cmd-1"}, map[string]any{"query": "x"}},
				Labels: []string{"command", "handle", "query"},
			},
			casegen.Knob{
				Name: "python_outside_attempts",
				Facts: []string{
					"paintedwolf.python_outside_attempts",
					"paintedwolf.python_outside_paths_display",
					"paintedwolf.python_outside_withheld",
					"paintedwolf.python_folders_display",
				},
				Values: []any{int32(0), int32(1)},
			},
			casegen.Knob{
				Name: "python_outside_looks",
				Facts: []string{
					"paintedwolf.python_outside_looks",
					"paintedwolf.python_outside_looks_display",
				},
				Values: []any{"", outsideLookShown, outsideLookWithheld}, Labels: []string{"none"},
			},
			casegen.Knob{
				Name: "python_outside_read_route",
				Facts: []string{
					"paintedwolf.python_outside_read_route",
					"paintedwolf.python_outside_route_command",
				},
				Values: p.outsideRoutes,
			})
	case entryPublication:
		knobs = append(knobs, casegen.Knob{
			Name:   "reference_stream",
			Facts:  []string{"paintedwolf.secret_unresolved_places", "paintedwolf.secret_unresolved_places_display"},
			Values: []any{defaultReferenceStream, "stderr"},
		})
	case entryCredential:
		values := make([]any, len(credentialValues))
		for i, v := range credentialValues {
			values[i] = v
		}
		credFacts := []string{"paintedwolf.credential_length", "paintedwolf.credential_distinct_words", "paintedwolf.credential_longest_run", "paintedwolf.credential_run_classes", "paintedwolf.listed"}
		knobs = append(knobs,
			casegen.Knob{Name: "content", Facts: credFacts, Values: values},
			casegen.Knob{Name: "harvested", Facts: []string{"paintedwolf.credential_harvested"}, Values: []any{false, true}},
			casegen.Knob{Name: "ignored", Facts: []string{"paintedwolf.credential_ignored"}, Values: []any{false, true}},
			casegen.Knob{Name: "repeat", Facts: []string{"paintedwolf.credential_decisions"}, Values: []any{1, 2}},
		)
	}
	return knobs
}

func (p *CaseProducer) toolKnob(rule *oar.Rule, fallback string, sources []string) casegen.Knob {
	var values []any
	add := func(names ...string) {
		for _, n := range names {
			if n != "" && !slices.Contains(values, any(n)) && len(values) < 12 {
				values = append(values, n)
			}
		}
	}
	firstOf := func(names []string) []string { return names[:min(len(names), 1)] }
	add(firstOf(rule.Tools())...)
	add(firstOf(oarcore.ConjunctValues(rule.When, "tool"))...)
	add(firstOf(rule.Operations())...)
	if slices.Contains(p.references(sources...), fruitlessSearchFact) {
		// Only a search tool has a run of searches that found nothing.
		add(toolcontract.ToolGrep)
	}
	add(fallback, "command", "recall", "task")
	add(rule.Tools()...)
	add(literals("tool", sources...)...)
	add(literals("paintedwolf.operation", sources...)...)
	add("read", "write")
	if readsMCPCode(sources) {
		add(mcpFixtureTool)
	}
	return casegen.Knob{Name: "tool", Facts: []string{"tool", "paintedwolf.operation", casegen.AnyFact}, Values: values}
}

func (p *CaseProducer) codeKnob(rule *oar.Rule, sources []string) casegen.Knob {
	var values []any
	codes := slices.Concat(oarcore.ConjunctValues(rule.When, "paintedwolf.rejection_code"), literals("paintedwolf.rejection_code", sources...), p.altCodes, p.otherOperationCode(rule))
	if readsMCPCode(sources) {
		codes = append(codes, mcp.MCPServerCodePrefix+"FIXTURE")
	}
	for _, c := range codes {
		if !slices.Contains(values, any(c)) {
			values = append(values, c)
		}
	}
	return casegen.Knob{Name: "code", Facts: []string{"paintedwolf.rejection_code", casegen.AnyFact}, Values: values}
}

// otherOperationCode is the code of the first tool.rejected rule that
// requires operations rule never selects: delivered for rule's operation,
// that rule cannot fire before it.
func (p *CaseProducer) otherOperationCode(rule *oar.Rule) []string {
	own := slices.Concat(rule.Operations(), rule.Tools())
	for _, r := range p.stock.Rules.OnAnchor(oar.AnchorToolRejected) {
		ops, codes := r.Operations(), oarcore.ConjunctValues(r.When, "paintedwolf.rejection_code")
		if r != rule && len(ops) > 0 && len(codes) > 0 && len(own) > 0 && !slices.ContainsFunc(ops, func(o string) bool { return slices.Contains(own, o) }) {
			return codes[:1]
		}
	}
	return nil
}

// mcpFixtureTool is a qualified MCP tool name; a rejection of an mcp_ tool
// publishes its code as the MCP machine code (toolfeedback.ApplyToolRejectObservations).
const mcpFixtureTool = "mcp_fixture_tool"

func readsMCPCode(sources []string) bool {
	for _, src := range sources {
		refs, _ := oarcore.ConditionReferences(src)
		if slices.Contains(refs, "mcp_error_code") {
			return true
		}
	}
	return false
}

func (p *CaseProducer) cellKnob(recipient string) casegen.Knob {
	cells := p.cells[recipient]
	k := casegen.Knob{Name: "cell", Facts: []string{"paintedwolf.session_mode", "paintedwolf.session_posture", "paintedwolf.tool_profile", casegen.AnyFact}}
	for i, c := range cells {
		k.Values = append(k.Values, i)
		k.Labels = append(k.Labels, c.Label)
	}
	return k
}

func (p *CaseProducer) surfaceKnob(sources []string) casegen.Knob {
	values := []any{p.cells[RecipientCoordinator][0].SurfaceID}
	for _, s := range slices.Concat(literals("paintedwolf.surface", sources...), p.modeSurfaces, cellSurfaces(p.cells[RecipientCoordinator])) {
		if !slices.Contains(values, any(s)) {
			values = append(values, s)
		}
	}
	return casegen.Knob{Name: "surface", Facts: slices.Clone(surfaceDependentFacts), Values: values}
}

func cellSurfaces(cells []AuthCell) []string {
	var out []string
	for _, c := range cells {
		out = append(out, c.SurfaceID)
	}
	return out
}

func modeKnob(base api.SessionMode) casegen.Knob {
	values := []any{base}
	for _, m := range api.AllSessionModeValues() {
		if m != base {
			values = append(values, m)
		}
	}
	return casegen.Knob{Name: "mode", Facts: []string{"paintedwolf.session_mode"}, Values: values}
}

// factKnob is a typed input for fact: occurrence data or the GuardContext
// field its producer sets. Producer-established facts have none.
func (p *CaseProducer) factKnob(prefix, fact string, sources []string, base any) (casegen.Knob, bool) {
	if producerFacts[fact] || slices.Contains(systemFacts, fact) || isSurfaceDependentFact(fact) || !strings.HasPrefix(fact, "paintedwolf.") {
		return casegen.Knob{}, false
	}
	lits := literals(fact, sources...)
	var values []any
	switch p.env.Facts[fact].Type {
	case oarcore.TypeBool:
		values = []any{false, true}
	case oarcore.TypeString:
		values = []any{""}
		for _, l := range lits {
			values = append(values, l)
		}
		values = append(values, "fixture-1")
	case oarcore.TypeInt:
		values = []any{int64(0), int64(1), int64(2), int64(3), int64(4), int64(9), int64(16), int64(20), int64(32), int64(64), int64(128)}
	case oarcore.TypeListString:
		values = []any{[]string{}, []string{"item-1"}}
		for _, l := range lits {
			values = append(values, []string{l})
		}
		if len(lits) > 1 {
			values = append(values, lits)
		}
	default:
		return casegen.Knob{}, false
	}
	if base != nil {
		if i, ok := base.(int); ok {
			base = int64(i)
		}
		values = slices.DeleteFunc(values, func(v any) bool { return fmt.Sprint(v) == fmt.Sprint(base) })
		values = append([]any{base}, values...)
	}
	return casegen.Knob{Name: prefix + strings.TrimPrefix(fact, "paintedwolf."), Facts: []string{fact}, Values: values}, true
}

// field returns the GuardContext field behind fact, discovering it once.
func (p *CaseProducer) field(fact string) *factField {
	if f, ok := p.fields[fact]; ok {
		return f
	}
	var out *factField
	if f, ok := discoverFactField(fact, p.env.Facts[fact].Type); ok {
		out = &f
	}
	p.fields[fact] = out
	return out
}

func confineKnobs(sources []string, sshCauses []confine.SSHFailureCause) []casegen.Knob {
	signals := []any{[]string{}}
	lits := literals("paintedwolf.confine_signals", sources...)
	for mask := 1; mask < 1<<len(lits) && len(lits) <= 4; mask++ {
		var set []string
		for i, l := range lits {
			if mask&(1<<i) != 0 {
				set = append(set, l)
			}
		}
		signals = append(signals, set)
	}
	denial := []any{""}
	for _, l := range literals("paintedwolf.denial_subject", sources...) {
		denial = append(denial, l)
	}
	knobs := []casegen.Knob{
		{Name: "confine.applied", Facts: append([]string{"paintedwolf.confine_applied"}, confineFacts...), Values: []any{true, false}},
		{Name: "confine.running", Facts: []string{"paintedwolf.process_running", "paintedwolf.failed_stages", "paintedwolf.sandbox_advice_applies"}, Values: []any{false, true}},
		{Name: "confine.refused_program", Facts: []string{
			"paintedwolf.refused_failed_commands", "paintedwolf.refused_failed_operations",
			"paintedwolf.refused_stopped_commands", "paintedwolf.refused_stopped_operations",
			"paintedwolf.sandbox_advice_applies", "paintedwolf.failed_stages",
		}, Values: refusedProgramEnds},
		{Name: "confine.settled", Facts: settledFacts, Values: settledValues()},
		{Name: "confine.output_open", Facts: []string{"paintedwolf.output_left_open"}, Values: []any{false, true}},
		{Name: "confine.failed", Facts: []string{"paintedwolf.failed_stages"}, Values: []any{[]string{}, []string{"run"}}},
		{Name: "confine.signals", Facts: []string{"paintedwolf.confine_signals"}, Values: signals},
		{Name: "confine.denial", Facts: []string{"paintedwolf.denial_subject"}, Values: denial},
	}
	if reads(sources, "paintedwolf.git_transport_cause", "paintedwolf.git_transport_outside_sandbox") {
		causes := causeDomain(confine.GitTransportCauseNone, confine.GitTransportCauses(), literals("paintedwolf.git_transport_cause", sources...),
			reads(sources, "paintedwolf.git_transport_outside_sandbox"), confine.GitTransportCause.OutsideSandbox)
		knobs = append(knobs, casegen.Knob{
			Name: "confine.git_transport", Facts: []string{"paintedwolf.git_transport_cause", "paintedwolf.git_transport_outside_sandbox"}, Values: causes,
		})
	}
	if reads(sources, "paintedwolf.ssh_failure_cause", "paintedwolf.ssh_failure_outside_sandbox") {
		causes := causeDomain(confine.SSHFailureNone, sshCauses, literals("paintedwolf.ssh_failure_cause", sources...),
			reads(sources, "paintedwolf.ssh_failure_outside_sandbox"), confine.SSHFailureCause.OutsideSandbox)
		if slices.Contains(causes, any(confine.SSHFailureIdentitiesRequested)) && !slices.Contains(causes, any(confine.SSHFailureAgentRequired)) {
			causes = append(causes, confine.SSHFailureAgentRequired)
		}
		knobs = append(knobs, casegen.Knob{
			Name: "confine.ssh_failure", Facts: []string{"paintedwolf.ssh_failure_cause", "paintedwolf.ssh_agent_socket", "paintedwolf.ssh_failure_outside_sandbox"}, Values: causes,
		})
	}
	if reads(sources, "paintedwolf.approved_write_paths", "paintedwolf.approved_read_paths",
		"paintedwolf.declined_write_paths", "paintedwolf.declined_read_paths",
		"paintedwolf.pending_write_paths", "paintedwolf.pending_read_paths") {
		sets := make([]any, 0, len(AccessReviewSets))
		for _, set := range AccessReviewSets {
			sets = append(sets, set)
		}
		knobs = append(knobs, casegen.Knob{Name: "confine.reviews", Facts: []string{
			"paintedwolf.approved_write_paths", "paintedwolf.approved_read_paths",
			"paintedwolf.declined_write_paths", "paintedwolf.declined_read_paths",
			"paintedwolf.pending_write_paths", "paintedwolf.pending_read_paths", "paintedwolf.user_guidance",
		}, Values: sets})
	}
	for i, set := range generatedRefusalSets {
		knobs = append(knobs, casegen.Knob{Name: fmt.Sprintf("refusal.%d", i), Facts: refusalFacts(set), Values: []any{false, true}})
	}
	return knobs
}

// refusalFacts names the facts observeSandboxRefusals publishes for set.
func refusalFacts(set []confine.SandboxRefusal) []string {
	var out []string
	for _, r := range set {
		if r.Layer == confine.FloorRecoveryStore {
			out = append(out, "paintedwolf.refused_recovery_paths")
		}
		if r.Layer == confine.FloorPathRule {
			out = append(out, "paintedwolf.refused_rule_paths", "paintedwolf.refused_path_rules")
		}
		if r.Layer == confine.FloorProjectRule {
			out = append(out, "paintedwolf.refused_rule_paths", "paintedwolf.refused_project_rule", "paintedwolf.refused_project_rule_file", "paintedwolf.refused_project_rule_message")
		}
		if r.ProjectFolder != nil {
			out = append(out, "paintedwolf.refused_project_folders", "paintedwolf.made_project_folders", "paintedwolf.unfinished_clones")
		}
		switch r.Recovery {
		case confine.RecoverCredentialStore:
			out = append(out, "paintedwolf.refused_credential_store_paths")
		case confine.RecoverSocketPath:
			if r.OwnSocketReferenceAvailable {
				out = append(out, "paintedwolf.own_socket_reference_available", "paintedwolf.refused_own_socket_paths")
			} else {
				out = append(out, "paintedwolf.refused_socket_paths")
			}
		case confine.RecoverOutboundPort:
			out = append(out, "paintedwolf.refused_connect_ports")
		case confine.RecoverLocalListen:
			if strings.HasSuffix(r.Target, ":0") {
				out = append(out, "paintedwolf.refused_listen_any_port")
			} else {
				out = append(out, "paintedwolf.refused_listen_ports")
			}
		case confine.RecoverProcessControl:
			out = append(out, "paintedwolf.refused_signals")
		case confine.RecoverNestedSandbox:
			out = append(out, "paintedwolf.refused_nested_sandbox_processes")
		case confine.RecoverHostExecution:
			out = append(out, "paintedwolf.unsandboxed_refusals")
		case confine.RecoverWriteRoot, confine.RecoverReadPath, confine.RecoverNone:
			out = append(out, "paintedwolf.refused_write_paths", "paintedwolf.ordinary_write_paths", "paintedwolf.refused_write_grants",
				"paintedwolf.ordinary_write_grants", "paintedwolf.refused_read_paths", "paintedwolf.refused_read_grants",
				"paintedwolf.refused_multiple_read_grants", "paintedwolf.refused_terminal_read_paths", "paintedwolf.refused_terminal_write_paths")
		}
	}
	if len(out) > 0 {
		out = append(out, "paintedwolf.refused_capability_families")
	}
	return out
}

// causeDomain is the knob domain for a cause enumeration: no cause, each cause
// the condition names, and, when the condition reads the cause's
// outside-sandbox property, the first cause with each property value.
func causeDomain[C ~string](none C, all []C, named []string, readsProperty bool, outside func(C) bool) []any {
	out := []any{none}
	seen := map[bool]bool{}
	for _, cause := range all {
		if slices.Contains(named, string(cause)) || (readsProperty && !seen[outside(cause)]) {
			out = append(out, cause)
			seen[outside(cause)] = true
		}
	}
	return out
}

// reads reports whether any source condition references one of facts.
func reads(sources []string, facts ...string) bool {
	for _, src := range sources {
		refs, _ := oarcore.ConditionReferences(src)
		for _, f := range facts {
			if slices.Contains(refs, f) {
				return true
			}
		}
	}
	return false
}

// occurrence is one generated case's producer inputs.
type occurrence struct {
	rule                  *oar.Rule
	recipient             string
	cell                  AuthCell
	sessID                string
	tool                  string
	code                  policycode.Code
	mcpCode               string
	data                  map[string]any
	fields                []fieldValue
	confine               confine.Observation
	system                *osrefusal.Refusal
	refusals              []int
	doomCount             int
	doomCode              string
	noSession             bool
	args                  map[string]any
	worktree              string
	pythonOutsideAttempts int32
	pythonOutsideLook     string
	pythonOutsideRoute    oar.PythonOutsideReadRoute
	referenceStream       string
	checkUnverifiable     bool
	count                 int
	fruitlessSearches     int
	content               string
	harvested             bool
	ignored               bool
	repeat                int
}

type fieldValue struct {
	f *factField
	v any
}

func (p *CaseProducer) occurrence(rule *oar.Rule, recipient string, knobs []casegen.Knob, s casegen.Setting) *occurrence {
	o := &occurrence{rule: rule, recipient: recipient, data: map[string]any{}, count: 1, repeat: 1, content: credentialValues[0], args: map[string]any{"command": "run"}}
	o.confine.Applied = true
	refusedProgram := ""
	for _, k := range knobs {
		if k.Name == "cell" {
			o.cell = p.cells[recipient][s.Value(k).(int)]
		}
	}
	if rule.Anchor == oar.AnchorToolRejected {
		maps.Copy(o.data, defaultOccurrenceSample(rule))
	}
	for _, k := range knobs {
		v := s.Value(k)
		switch name := k.Name; {
		case name == "tool":
			o.tool = v.(string)
		case name == "code":
			code := v.(string)
			o.code, _ = registered.Lookup(code)
			if strings.HasPrefix(code, mcp.MCPServerCodePrefix) {
				// A server code stays the machine code; undeclared, it raises MCP_TOOL_ERROR.
				o.mcpCode = code
				if o.code.IsZero() {
					o.code = policycode.McpToolError
				}
			}
		case name == "surface":
			o.cell.SurfaceID = v.(string)
		case name == "mode":
			o.cell.Mode = v.(api.SessionMode)
		case name == "system_kind":
			ref := osrefusal.Refusal{Kind: v.(osrefusal.Kind), Path: "/work/file"}
			if rule.Anchor == oar.AnchorToolRejected {
				maps.Copy(o.data, ref.Facts())
			} else if ref.Kind != osrefusal.KindNone {
				o.system = &ref
			}
		case name == "confine.applied":
			o.confine.Applied = v.(bool)
		case name == "confine.running":
			if o.confine.Running = v.(bool); o.confine.Running {
				o.confine.RunningHandle = runningJob
			}
		case name == "confine.refused_program":
			refusedProgram = v.(string)
		case name == "confine.settled":
			o.confine.Settled = v.(confine.Settled)
		case name == "confine.output_open":
			o.confine.OutputLeftOpen = v.(bool)
		case name == "confine.failed":
			o.confine.FailedStages = v.([]string)
		case name == "confine.signals":
			o.confine.Signals = v.([]string)
		case name == "confine.denial":
			o.confine.DenialSubject = v.(string)
		case name == "confine.git_transport":
			if cause := v.(confine.GitTransportCause); cause != confine.GitTransportCauseNone {
				o.confine.GitTransports = []confine.GitTransportObservation{{
					Command: "git fetch origin", ExitCode: 128, Cause: cause, Destination: "git.example:22",
				}}
			}
		case name == "confine.ssh_failure":
			cause := v.(confine.SSHFailureCause)
			if cause != confine.SSHFailureNone {
				recovery := confine.SSHRecoveryObservation{Client: "git", Stage: "git fetch origin", Destination: "git.example:22", Cause: cause}
				if cause == confine.SSHFailureIdentitiesRequested || cause == confine.SSHFailureAgentRequired {
					recovery.AgentSocket = "/tmp/pw-test-agent.sock"
				}
				o.confine.SSHRecoveries = []confine.SSHRecoveryObservation{recovery}
			}
		case strings.HasPrefix(name, "refusal."):
			if v.(bool) {
				i, _ := strconv.Atoi(strings.TrimPrefix(name, "refusal."))
				o.refusals = append(o.refusals, i)
			}
		case name == "confine.reviews":
			o.confine.Reviews = v.([]confine.AccessReview)
		case name == "doom.count":
			o.doomCount = v.(int)
		case name == "doom.code":
			o.doomCode = v.(string)
		case name == "session":
			o.noSession = !v.(bool)

		case name == "fruitless_searches":
			o.fruitlessSearches = v.(int)
		case name == "count":
			o.count = v.(int)
		case name == "args":
			o.args = v.(map[string]any)
		case name == "worktree":
			o.worktree = v.(string)
		case name == "python_outside_attempts":
			o.pythonOutsideAttempts = v.(int32)
		case name == "python_outside_looks":
			o.pythonOutsideLook = v.(string)
		case name == "python_outside_read_route":
			o.pythonOutsideRoute = v.(oar.PythonOutsideReadRoute)
		case name == "reference_stream":
			o.referenceStream = v.(string)
		case name == "check_unverifiable":
			o.checkUnverifiable = v.(bool)
		case name == "content":
			o.content = v.(string)
		case name == "harvested":
			o.harvested = v.(bool)
		case name == "ignored":
			o.ignored = v.(bool)
		case name == "repeat":
			o.repeat = v.(int)
		case strings.HasPrefix(name, "data."):
			o.data[strings.TrimPrefix(name, "data.")] = v
		case strings.HasPrefix(name, "gc."):
			o.fields = append(o.fields, fieldValue{p.field("paintedwolf." + strings.TrimPrefix(name, "gc.")), v})
		}
	}
	for _, i := range o.refusals {
		o.confine.Refusals.Refusals = append(o.confine.Refusals.Refusals, generatedRefusalSets[i]...)
	}
	if refusedProgram != "" {
		if len(o.refusals) == 0 {
			o.confine.Refusals.Refusals = slices.Clone(anyRefusal)
		}
		endRefusedProgram(&o.confine, refusedProgram)
	}
	return o
}

// Run delivers one generated occurrence through the anchor's production
// producer with atom observation on and returns the recorded evaluations of
// site on recipient.
func (p *CaseProducer) Run(ctx context.Context, site, recipient, id string, knobs []casegen.Knob, s casegen.Setting) ([]casegen.Vector, error) {
	rule, _ := p.ruleOf(site)
	if rule == nil {
		return nil, fmt.Errorf("no rule for %s", site)
	}
	entry := caseEntries[rule.Anchor]
	o := p.occurrence(rule, recipient, knobs, s)
	h, err := p.harnessFor(knobs, s)
	if err != nil {
		return nil, err
	}
	p.h = h
	defer func() { p.h = p.stock }()
	p.runs++
	o.sessID = fmt.Sprintf("gen-%d", p.runs)

	tracker := hoststate.NewCoverageTracker()
	tracker.ObserveConditions(nil, p.partition)
	tracker.SetCase(id)
	ctx, restore := tracker.ScopeRuleRecording(ctx)
	err = p.deliver(ctx, entry, o)
	restore()
	if err != nil {
		return nil, err
	}
	_ = p.h.takeAdvisories()
	p.h.resetExercisedEdges()

	var out []casegen.Vector
	for _, c := range tracker.Conditions() {
		if c.Family != "oar" {
			continue
		}
		p.merge(c)
		if c.Site != site {
			continue
		}
		for _, v := range c.Vectors {
			if v.Partition == recipient && v.Recomposes {
				out = append(out, vectorOf(c.Atoms, v))
			}
		}
	}
	return out, nil
}

// harnessFor is the harness of the case's catalog: stock, or stock with the
// named policy units disabled.
func (p *CaseProducer) harnessFor(knobs []casegen.Knob, s casegen.Setting) (*Harness, error) {
	for _, k := range knobs {
		if k.Name != "catalog" {
			continue
		}
		ids, _ := s.Value(k).([]string)
		if len(ids) == 0 {
			return p.stock, nil
		}
		key := strings.Join(ids, ",")
		if h, ok := p.without[key]; ok {
			return h, nil
		}
		units := make([]string, len(ids))
		for i, id := range ids {
			units[i] = "policy/" + id
		}
		h, err := p.disabled(units)
		if err != nil {
			return nil, fmt.Errorf("catalog without %v: %w", ids, err)
		}
		p.without[key] = h
		return h, nil
	}
	return p.stock, nil
}

func (p *CaseProducer) deliver(ctx context.Context, entry caseEntry, o *occurrence) error {
	h := p.h
	var cctx context.Context
	var sess *api.Session
	// A doom-loop check reads its session's counts, so it always has one.
	if o.noSession && o.doomCount == 0 && o.doomCode == "" {
		cctx = toolreach.WithRequest(ctx, o.cell.Reach)
	} else {
		h.bindSession(o.sessID, o.cell)
		cctx, sess = o.cell.Context(ctx, o.sessID), o.cell.Session(o.sessID)
	}
	switch entry.kind {
	case entryRejected:
		if o.doomCount > 0 || o.doomCode != "" {
			_, _ = h.Policy.FormatDoomLoopReject(cctx, o.sessID, o.tool, maps.Clone(o.data), o.doomCount, o.doomCode)
			break
		}
		_ = h.BlockPlane.RejectObservation(cctx, o.tool, o.cell.ProfileID, nil, &toolrejection.ToolReject{Code: o.code, MCPServerCode: o.mcpCode, Data: o.data})
	case entryBlock:
		_, _, _ = h.Policy.Block(cctx, o.rule.Anchor, sess, o.tool, nil, func(gc *oar.GuardContext) error {
			if o.rule.Anchor == oar.AnchorWorkerReportCheck && o.recipient == RecipientWorker {
				gc.ObserveWorkerSessionRole()
			}
			for _, fv := range o.fields {
				if fv.f != nil {
					fv.f.set(gc, fv.v)
				}
			}
			if len(o.data) > 0 {
				if gc.ObservationData == nil {
					gc.ObservationData = map[string]any{}
				}
				maps.Copy(gc.ObservationData, o.data)
			}
			return nil
		})
	case entryAfterTool:
		if o.pythonOutsideRoute != "" {
			_, _, _ = h.Policy.Block(cctx, oar.AnchorToolPost, sess, o.tool, maps.Clone(o.args), func(gc *oar.GuardContext) error {
				gc.Invocation.PythonOutsideAttempts = int64(o.pythonOutsideAttempts)
				gc.Invocation.PythonOutsideReadRoute = o.pythonOutsideRoute
				if gc.ObservationData == nil {
					gc.ObservationData = map[string]any{}
				}
				gc.ObservationData["python_outside_paths_display"] = `"/etc/hosts"`
				gc.ObservationData["python_outside_withheld"] = false
				gc.ObservationData["python_folders_display"] = "$repo"
				return nil
			})
			return nil
		}
		facts := guidance.ToolResultFacts{Confine: o.confine}
		facts.SystemRefusal = o.system
		if o.checkUnverifiable {
			facts = facts.WithCode(policycode.VerifyUnverifiable)
		}
		if o.pythonOutsideAttempts > 0 {
			facts = facts.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
				Summary: &pythonruntime.OutsidePathSummary{
					Attempts: o.pythonOutsideAttempts,
					Samples: []pythonruntime.OutsidePathSample{{
						Path:   "/etc/hosts",
						PathID: sha256.Sum256([]byte("/etc/hosts")),
					}},
				},
				FolderVars: []string{"repo"},
			})
		}
		if o.pythonOutsideLook != "" {
			look := pythonruntime.OutsidePathSample{Path: "/opt/data.csv", PathID: sha256.Sum256([]byte("/opt/data.csv"))}
			if o.pythonOutsideLook == outsideLookWithheld {
				look.Path, look.Withheld = "", true
			}
			facts = facts.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
				Summary:    &pythonruntime.OutsidePathSummary{Looked: []pythonruntime.OutsidePathSample{look}},
				FolderVars: []string{"repo"},
			})
		}
		if o.worktree != "" {
			snap, cleanup, err := p.worktree.snapshot(ctx, o.worktree)
			defer cleanup()
			if err != nil {
				return err
			}
			facts.IndexWatch = snap
		}
		args := maps.Clone(o.args)
		for range o.fruitlessSearches {
			args["query"], args["pattern"] = "x", "x"
			if _, err := h.DoomLoop.RecordSearchOutcome(cctx, o.sessID, o.tool, args, false); err != nil {
				return err
			}
		}
		_, _ = h.Policy.AfterTool(cctx, sess, o.tool, args, "ok", o.count, facts)
	case entryPublication:
		_, _ = h.Policy.AfterTool(cctx, sess, o.tool, maps.Clone(o.args), "ok", 1, PublicationFacts(o.referenceStream))
	case entryCredential:
		if o.harvested {
			for _, root := range []string{o.sessID, "coord-parent-" + o.sessID} {
				h.Harvest.Harvest(secretharvest.ContainerRead{RootSessionID: root, Container: ".env", Content: []byte("SERVICE_SECRET=" + o.content + "\n")})
			}
		}
		h.ignoreCredentials = o.ignored
		for range o.repeat {
			_, _ = h.Policy.AfterTool(cctx, sess, o.tool, map[string]any{"content": "API_TOKEN=" + o.content + "\n"}, "ok", 1, guidance.ToolResultFacts{})
		}
		h.ignoreCredentials = false
	}
	return nil
}

func vectorOf(atoms []string, v hoststate.ObservedVector) casegen.Vector {
	out := casegen.Vector{Truths: map[string]independence.Truth{}, Decision: v.Decision, Evaluated: true}
	for i, a := range atoms {
		if i >= len(v.Atoms) {
			break
		}
		if prev, ok := out.Truths[a]; ok && prev != v.Atoms[i] {
			out.Truths[a] = independence.Unknown
			continue
		}
		out.Truths[a] = v.Atoms[i]
	}
	return out
}

func (p *CaseProducer) merge(c hoststate.ObservedCondition) {
	cur := p.observed[c.Site]
	if cur == nil {
		cp := c
		cp.Vectors = nil
		p.observed[c.Site], cur = &cp, &cp
	}
	for _, e := range c.Errors {
		if !slices.Contains(cur.Errors, e) {
			cur.Errors = append(cur.Errors, e)
		}
	}
	for _, v := range c.Vectors {
		if !slices.ContainsFunc(cur.Vectors, func(w hoststate.ObservedVector) bool {
			return w.Decision == v.Decision && w.Partition == v.Partition && slices.Equal(w.Atoms, v.Atoms)
		}) {
			cur.Vectors = append(cur.Vectors, v)
		}
	}
}

// Observations returns every OAR guard evaluation the generated cases
// produced, each distinct vector with the case that first produced it.
func (p *CaseProducer) Observations() []hoststate.ObservedCondition {
	out := make([]hoststate.ObservedCondition, 0, len(p.observed))
	for _, id := range slices.Sorted(maps.Keys(p.observed)) {
		out = append(out, *p.observed[id])
	}
	return out
}

// Runs counts the generated cases delivered.
func (p *CaseProducer) Runs() int { return p.runs }
