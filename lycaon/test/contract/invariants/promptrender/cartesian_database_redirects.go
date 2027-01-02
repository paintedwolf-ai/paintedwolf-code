package promptrender

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// databaseRedirect is one attempted operation on the database namespace.
type databaseRedirect struct {
	tool   string
	code   policycode.Code
	access projectpaths.DatabaseAccess
}

func databaseRedirects() []databaseRedirect {
	out := []databaseRedirect{
		{tool: "command", code: policycode.CommandDatabaseNameUnknown},
		{tool: "command", code: policycode.CommandDatabasePrivatePath},
		{tool: "python", code: policycode.PythonDatabaseProtected},
	}
	for _, access := range []projectpaths.DatabaseAccess{projectpaths.DatabaseRawRead, projectpaths.DatabaseCopy, projectpaths.DatabaseWrite, projectpaths.DatabaseMetadata, projectpaths.DatabaseResolve, projectpaths.DatabaseLaunch} {
		out = append(out, databaseRedirect{tool: "command", code: policycode.CommandDatabaseOperandProtected, access: access})
	}
	return out
}

// databaseVisibleCounts straddle the listing cap.
var databaseVisibleCounts = []int{0, 1, toolrejection.DatabaseVisibleCap, toolrejection.DatabaseVisibleCap + 3}

// DatabaseRedirectExecution is one distinct delivered redirect call paired with
// its frozen authority equivalence key, binding, and destination state.
type DatabaseRedirectExecution struct {
	Role                 string
	ProfileID            string
	SurfaceID            string
	Mode                 string
	Posture              string
	CoordinatingReadOnly bool
	AuthDigest           string
	Tool                 string
	Command              string
	Module               string
	Need                 string
	ArgsJSON             string
	AfterLoad            bool
	LoadedTool           string
	VisibleCount         int
	Save                 bool
	Writable             bool
	Python               bool
}

// DatabaseRedirectSpec carries the frozen recipient authority and session state
// for a DatabaseRedirectExecution key so execution never substitutes a wider
// synthetic reach or plan.
type DatabaseRedirectSpec struct {
	Auth                 hoststate.TurnAuthority
	Mode                 api.SessionMode
	Posture              api.SessionPosture
	CoordinatingReadOnly bool
}

func (sum *CartesianSummary) addDatabaseRedirectCall(exec DatabaseRedirectExecution, spec DatabaseRedirectSpec, n int) {
	if sum.DatabaseRedirectCalls == nil {
		sum.DatabaseRedirectCalls = map[DatabaseRedirectExecution]int{}
		sum.DatabaseRedirectSpecs = map[DatabaseRedirectExecution]DatabaseRedirectSpec{}
	}
	sum.DatabaseRedirectCalls[exec] += n
	if _, exists := sum.DatabaseRedirectSpecs[exec]; !exists {
		sum.DatabaseRedirectSpecs[exec] = spec
	}
}

// runDatabaseRedirects renders every attempted operation for every
// authority cell, and crosses save reach, SQL write authority, the visible
// operand count and Python reach with every operation once per recovery class:
// the cells that share role, mode, posture and the reach the recovery copy and
// its calls depend on. A refusal lists exactly the visible operands it was
// given, never a hidden one, and offers only calls the recipient can make: the
// discovery of the first visible database, a namespace listing when names were
// left out, and Python's sqlite3 help where the managed Python route is
// reachable.
func runDatabaseRedirects(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	widest := databaseRecoveryFacts(toolrejection.DatabaseVisibleCap+3, true, true, true)
	classes := map[string]bool{}
	crossed := make([]bool, len(cells))
	for i, cell := range cells {
		key := databaseRecoveryClass(ctx, cell, widest)
		crossed[i] = !classes[key]
		classes[key] = true
	}
	return runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		return observeDatabaseRedirects(ctx, s, h, cell, crossed[i], widest, part)
	})
}

// observeDatabaseRedirects delivers every redirect to one recipient, with
// every combination of recovery facts when crossed.
func observeDatabaseRedirects(ctx context.Context, s *Stock, h *oarproducers.Harness, cell oarproducers.AuthCell, crossed bool, widest toolrejection.DatabaseRecovery, sum *CartesianSummary) error {
	recipient := cell.RefusalRecipient()
	for _, redirect := range databaseRedirects() {
		if !crossed {
			if err := observeDatabaseRedirect(ctx, s, h, cell, recipient, redirect, widest, toolrejection.DatabaseVisibleCap+3, sum); err != nil {
				return err
			}
			continue
		}
		for _, save := range []bool{false, true} {
			for _, writable := range []bool{false, true} {
				for _, count := range databaseVisibleCounts {
					pythons := []bool{false}
					if redirect.tool == "python" || redirect.access == projectpaths.DatabaseRawRead {
						pythons = append(pythons, true)
					}
					for _, python := range pythons {
						if err := observeDatabaseRedirect(ctx, s, h, cell, recipient, redirect, databaseRecoveryFacts(count, save, writable, python), count, sum); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

// databaseRecoveryClass keys the inputs a database redirect's copy and calls
// read from the recipient.
func databaseRecoveryClass(ctx context.Context, cell oarproducers.AuthCell, facts toolrejection.DatabaseRecovery) string {
	return fmt.Sprintf("%s|%s|%s|%d|%d|%v|%v|%v|%v|%v|%v|%v|%v", cell.Role, cell.Mode, cell.Posture, cell.Reach.Status("command"), cell.Reach.Status("python"),
		cell.Reach.AcceptsField("command", "command"), cell.Reach.AcceptsField("python", "module"),
		cell.Reach.ProgramMode("sqlite3", "query"), cell.Reach.ProgramMode("sqlite3", "session"), cell.Reach.RedirectPublication(),
		cell.Reach.ProgramInvocation(ctx, "sqlite3", "-readonly", facts.Discovery, ".tables"), cell.Reach.ProgramInvocation(ctx, "ls", facts.Namespace), cell.IsBoundary)
}

func observeDatabaseRedirect(ctx context.Context, s *Stock, h *oarproducers.Harness, cell oarproducers.AuthCell, recipient oarproducers.RefusalRecipient, redirect databaseRedirect, facts toolrejection.DatabaseRecovery, visibleCount int, sum *CartesianSummary) error {
	hidden := recordrelations.QuotedOperand("db", "hidden-label.db")
	rejection := &toolrejection.ToolReject{Code: redirect.code, NoFallback: true, Data: map[string]any{"path": "@db/hidden-label.db", "database_discovery": hidden}}
	if redirect.access != "" {
		rejection.Data[string(redirect.access)] = true
	}
	rejection.DatabaseRecovery = func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) { return facts, true }
	args := map[string]any{"command": `cat "$db/hidden-label.db"`}
	if redirect.tool == "python" {
		args = map[string]any{"code": "open('@db/hidden-label.db')"}
	}
	rejectionID := fmt.Sprintf("database-redirect/%+v/%+v", redirect, facts)
	obs := h.ObserveRejectedToolOnce(ctx, cell, recipient, rejectionID, redirect.tool, args, rejection)
	label := fmt.Sprintf("database-redirect/%s/%s/save=%v/writable=%v/visible=%d/more=%d/python=%v/%s", redirect.code, redirect.access, facts.Save, facts.Writable, len(facts.Visible), facts.More, facts.Python, cell.Label)
	if err := checkDatabaseRedirect(ctx, cell, redirect, facts, obs); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	sum.DatabaseRedirectCells++
	if len(obs.NextCalls) == 0 {
		sum.DatabaseRedirectNoCalls++
	} else {
		spec := DatabaseRedirectSpec{
			Auth:                 cell.Auth,
			Mode:                 cell.Mode,
			Posture:              cell.Posture,
			CoordinatingReadOnly: cell.CoordinatingReadOnly,
		}
		loadedTools := map[string]bool{}
		for _, call := range obs.NextCalls {
			cmd, _ := call.Args["command"].(string)
			mod, _ := call.Args["module"].(string)
			need, _ := call.Args["need"].(string)
			rawArgs, err := json.Marshal(call.Args)
			if err != nil {
				return fmt.Errorf("%s: marshal call args: %w", label, err)
			}
			afterLoad := loadedTools[call.Tool]
			loadedTool := ""
			if afterLoad {
				loadedTool = call.Tool
			}
			sum.addDatabaseRedirectCall(DatabaseRedirectExecution{
				Role:                 cell.Role,
				ProfileID:            cell.ProfileID,
				SurfaceID:            cell.SurfaceID,
				Mode:                 string(cell.Mode),
				Posture:              string(cell.Posture),
				CoordinatingReadOnly: cell.CoordinatingReadOnly,
				AuthDigest:           cell.Auth.Digest,
				Tool:                 call.Tool,
				Command:              cmd,
				Module:               mod,
				Need:                 need,
				ArgsJSON:             string(rawArgs),
				AfterLoad:            afterLoad,
				LoadedTool:           loadedTool,
				VisibleCount:         visibleCount,
				Save:                 facts.Save,
				Writable:             facts.Writable,
				Python:               facts.Python,
			}, spec, 1)
			if call.Tool == toolreach.LoaderTool && need != "" {
				loadedTools[need] = true
			}
		}
	}
	sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
	return nil
}

func databaseRecoveryFacts(count int, save, writable, python bool) toolrejection.DatabaseRecovery {
	facts := toolrejection.DatabaseRecovery{
		Namespace: workspace.QuotedNamespace("db"),
		Save:      save,
		Writable:  writable && count > 0,
		Python:    python && count > 0,
	}
	for i := range count {
		operand := recordrelations.QuotedOperand("db", fmt.Sprintf("visible-%d.db", i))
		if i == 0 {
			operand = visibleDatabase
		}
		if i < toolrejection.DatabaseVisibleCap {
			facts.Visible = append(facts.Visible, operand)
		} else {
			facts.More++
		}
		// Keep writable roots derived from SQL write authority independently of Save;
		// when multiple entries exist, index 1 stays read-only so Roots differs from Visible.
		if writable && (i == 0 || i > 1) {
			if len(facts.Roots) < toolrejection.DatabaseVisibleCap {
				facts.Roots = append(facts.Roots, operand)
			} else {
				facts.RootsMore++
			}
		}
	}
	if count > 0 {
		facts.Discovery = visibleDatabase
	}
	return facts
}

// checkDatabaseRedirect holds a delivered redirect to the recipient's facts
// and reach. Every offered call must be one the recipient can make.
func checkDatabaseRedirect(ctx context.Context, cell oarproducers.AuthCell, redirect databaseRedirect, facts toolrejection.DatabaseRecovery, obs oarproducers.DeliveredRefusalObservation) error {
	if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != redirect.code.String() || obs.Historical == "" {
		return fmt.Errorf("incomplete refusal %+v", obs)
	}
	if strings.Contains(obs.Body, "hidden-label") {
		return fmt.Errorf("hidden operand delivered")
	}
	reached := cell.Reach.AcceptsField("command", "command") || cell.Reach.AcceptsField("python", "module")
	for _, operand := range facts.Visible {
		if reached && !strings.Contains(obs.Body, operand) {
			return fmt.Errorf("visible operand %s missing", operand)
		}
	}
	discovery, listing, help := 0, 0, 0
	for _, call := range obs.NextCalls {
		switch {
		case call.Tool == toolreach.LoaderTool:
		case call.Tool == "command" && databaseDiscovery(ctx, call.Args["command"], visibleDatabase, ".tables"):
			discovery++
		case call.Tool == "command" && call.Args["command"] == "ls "+facts.Namespace:
			listing++
		case call.Tool == "python" && call.Args["module"] == "portablepython.help":
			help++
		default:
			return fmt.Errorf("unexpected call %+v", call)
		}
	}
	if discovery > 0 && (facts.Discovery == "" || !cell.Reach.ProgramInvocation(ctx, "sqlite3", "-readonly", facts.Discovery, ".tables")) {
		return fmt.Errorf("discovery offered without a visible, reachable database")
	}
	if listing > 0 && (facts.More == 0 || !cell.Reach.ProgramInvocation(ctx, "ls", facts.Namespace)) {
		return fmt.Errorf("listing offered without omitted names")
	}
	if help > 0 && (!facts.Python || !cell.Reach.AcceptsField("python", "module") || !cell.Reach.AcceptsField("command", "command") || cell.Reach.Status("command") != toolreach.Callable || !cell.Reach.ProgramMode("sqlite3", "query")) {
		return fmt.Errorf("python help offered without the managed Python route")
	}
	if redirect.code == policycode.CommandDatabaseOperandProtected && facts.Discovery != "" && cell.Reach.AcceptsField("command", "command") && cell.Reach.ProgramInvocation(ctx, "sqlite3", "-readonly", facts.Discovery, ".tables") && discovery != 1 {
		return fmt.Errorf("reachable discovery not offered")
	}
	return nil
}
