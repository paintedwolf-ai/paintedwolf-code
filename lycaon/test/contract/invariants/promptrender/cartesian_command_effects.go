package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// commandEffectMarks is the reach mark of each effect a command can be refused.
var commandEffectMarks = map[toolcontract.CommandEffectClass]string{
	toolcontract.CommandMutation:      toolcontract.ReachCommandMutation,
	toolcontract.CommandExternalExec:  toolcontract.ReachCommandExternalExec,
	toolcontract.CommandNetworkEgress: toolcontract.ReachCommandNetworkEgress,
}

type sampleCommandOp struct {
	class toolcontract.CommandEffectClass
	def   toolcontract.OperationDefinition
	bound toolcontract.BoundOperation
}

func loadSampleCommandOps() ([]sampleCommandOp, error) {
	lang, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	inv := toolcontract.OperationInvocation{
		Kind: toolcontract.ProgramChildInvocation,
		Identity: toolcontract.ExecutionIdentity{
			ProgramID:   "prog-cartesian",
			NodeID:      "node-1",
			ExecutionID: "exec-cartesian",
		},
		ActorID:       "actor-cartesian",
		SessionID:     "sess-cartesian",
		Scope:         toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: "proj-cartesian", RootID: "root-1", Directory: "/workspace"},
		SourceUnitID:  "src-cartesian",
		Span:          toolcontract.SourceSpan{StartByte: 0, EndByte: 7, Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	want := []toolcontract.CommandEffectClass{
		toolcontract.CommandMutation,
		toolcontract.CommandExternalExec,
		toolcontract.CommandNetworkEgress,
	}
	found := map[toolcontract.CommandEffectClass]sampleCommandOp{}
	for _, spec := range lang.Commands {
		for _, eff := range spec.Effects {
			ce, ceErr := eff.CommandEffects(nil)
			if ceErr != nil {
				continue
			}
			for _, cls := range want {
				if _, ok := found[cls]; ok {
					continue
				}
				bit, _ := toolcontract.NewCommandEffects(cls)
				if ce&bit == 0 {
					continue
				}
				// Pick a single-class operation for clean cause attribution.
				if len(ce.Classes()) != 1 {
					continue
				}
				def, defErr := toolcontract.CatalogCommandOperation(spec, lang.Language.Limits)
				if defErr != nil {
					return nil, defErr
				}
				bound, bErr := toolcontract.BindOperation(def, inv, spec.Name, eff.Mode, nil)
				if bErr != nil {
					return nil, bErr
				}
				found[cls] = sampleCommandOp{class: cls, def: def, bound: bound}
			}
		}
	}
	var out []sampleCommandOp
	for _, cls := range want {
		op, ok := found[cls]
		if !ok {
			return nil, fmt.Errorf("no single-class command operation found for %s", cls)
		}
		out = append(out, op)
	}
	return out, nil
}

func realExecutorForCell(baseProfiles []sandbox.ToolProfile, cell oarproducers.AuthCell) (*toolexecution.Executor, error) {
	postures, err := hoststate.Postures(nil)
	if err != nil {
		return nil, err
	}
	var postureEffects toolcontract.CommandEffects
	postureFound := false
	for _, p := range postures {
		if p.ID == cell.Posture {
			postureEffects = p.CommandEffects
			postureFound = true
			break
		}
	}
	if !postureFound {
		return nil, fmt.Errorf("unknown posture %q", cell.Posture)
	}
	ro, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		return nil, err
	}
	profs := slices.Clone(baseProfiles)
	for i := range profs {
		granted := profs[i].CommandEffects
		afterPosture := granted.RestrictClasses(postureEffects)
		profs[i].HeldByPosture = granted &^ afterPosture
		allowed := afterPosture
		if cell.Mode == api.SessionModeAsk {
			allowed = afterPosture.RestrictClasses(ro)
			profs[i].HeldByAskMode = afterPosture &^ allowed
		}
		profs[i].CommandEffects = allowed
	}
	profs = sandbox.ProfilesFor(profs, true)
	boundary := sandbox.NewBoundary(sandbox.Config{}, profs)
	return toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), cell.ProfileID), nil
}

func checkRenderedRefusalCause(label string, cell oarproducers.AuthCell, reject *toolrejection.ToolReject, body string) error {
	if mixed, _ := reject.Data["refusal_cause_mixed"].(bool); mixed {
		if strings.Contains(body, "switch to Agent mode") {
			return fmt.Errorf("%s: mixed-cause refusal offered switching to Agent mode: %s", label, body)
		}
		return nil
	}
	cause, _ := reject.Data[commandsurface.RejectRefusalCause].(string)
	if !toolrejection.RefusalCause(cause).Valid() {
		return fmt.Errorf("%s: missing or invalid refusal_cause %q in data %v", label, cause, reject.Data)
	}
	switch toolrejection.RefusalCause(cause) {
	case toolrejection.RefusalCauseAskMode:
		if !strings.Contains(body, "Ask mode") {
			return fmt.Errorf("%s: ask_mode refusal did not name Ask mode: %s", label, body)
		}
		if cell.Role == "coordinator" && !strings.Contains(body, "switch to Agent mode") {
			return fmt.Errorf("%s: coordinator ask_mode refusal did not offer switching to Agent mode: %s", label, body)
		}
		if cell.Role == "worker" && !strings.Contains(body, "coordinator") {
			return fmt.Errorf("%s: worker ask_mode refusal did not direct reporting to the coordinator: %s", label, body)
		}
	case toolrejection.RefusalCauseStartedInAskMode:
		if !strings.Contains(body, "launch-time Ask authority") && !strings.Contains(body, "started in Ask mode") {
			return fmt.Errorf("%s: started_in_ask_mode refusal did not name launch-time Ask authority: %s", label, body)
		}
		if strings.Contains(body, "switch to Agent mode") {
			return fmt.Errorf("%s: started_in_ask_mode refusal offered switching to Agent mode: %s", label, body)
		}
	case toolrejection.RefusalCausePosture:
		want := fmt.Sprintf("**%s** posture", cell.Posture)
		if !strings.Contains(body, want) {
			return fmt.Errorf("%s: posture refusal missing %q: %s", label, want, body)
		}
		if strings.Contains(body, "Ask mode") {
			return fmt.Errorf("%s: posture refusal falsely blamed Ask mode: %s", label, body)
		}
	case toolrejection.RefusalCauseStep:
		phase, _ := reject.Data["phase"].(string)
		if phase != "" {
			want := fmt.Sprintf("step **%s**", phase)
			if !strings.Contains(body, want) {
				return fmt.Errorf("%s: step refusal missing %q: %s", label, want, body)
			}
		} else {
			if !strings.Contains(strings.ToLower(body), "this step") {
				return fmt.Errorf("%s: no-workflow step refusal missing \"this step\": %s", label, body)
			}
			if strings.Contains(body, "a later step of this workflow") {
				return fmt.Errorf("%s: no-workflow step refusal falsely claimed a later step: %s", label, body)
			}
		}
		if cell.SurfaceID != "" && cell.SurfaceID != phase && strings.Contains(body, cell.SurfaceID) {
			return fmt.Errorf("%s: step refusal leaked surface ID %q: %s", label, cell.SurfaceID, body)
		}
		if strings.Contains(body, "Ask mode") {
			return fmt.Errorf("%s: step refusal falsely blamed Ask mode: %s", label, body)
		}
	case toolrejection.RefusalCauseProfile:
		want := fmt.Sprintf("profile **%s**", cell.ProfileID)
		if !strings.Contains(body, want) {
			return fmt.Errorf("%s: profile refusal missing %q: %s", label, want, body)
		}
		if strings.Contains(body, "Ask mode") {
			return fmt.Errorf("%s: profile refusal falsely blamed Ask mode: %s", label, body)
		}
	}
	return nil
}

// runCommandEffectRefusals refuses each effect that a cell's command does not
// hold through the real ProgramSurface and AdmitTerminalProgram paths.
func runCommandEffectRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	ops, err := loadSampleCommandOps()
	if err != nil {
		return err
	}
	baseProfiles, err := sandbox.LoadToolProfilesWithCatalog(s.Catalog)
	if err != nil {
		return err
	}
	defs := make([]toolcontract.OperationDefinition, 0, len(ops))
	for _, op := range ops {
		defs = append(defs, op.def)
	}
	faults := make([]error, len(cells))
	refused := make([]map[toolcontract.CommandEffectClass]bool, len(cells))
	seenCauses := make([]map[string]bool, len(cells))
	err = runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		if cell.Reach.Status("command") != toolreach.Callable {
			return nil
		}
		exec, execErr := realExecutorForCell(baseProfiles, cell)
		if execErr != nil {
			faults[i] = fmt.Errorf("%s: build executor: %w", cell.Label, execErr)
			return nil
		}
		surface, surfErr := exec.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{
			ProfileID: cell.ProfileID,
			SurfaceID: cell.SurfaceID,
		}, defs)
		if surfErr != nil {
			faults[i] = fmt.Errorf("%s: freeze surface: %w", cell.Label, surfErr)
			return nil
		}
		refused[i] = map[toolcontract.CommandEffectClass]bool{}
		seenCauses[i] = map[string]bool{}
		bodies := map[string]toolcontract.CommandEffectClass{}
		for _, op := range ops {
			class := op.class
			mark := commandEffectMarks[class]
			if cell.Auth.Reader.Held()[mark] {
				continue
			}
			label := fmt.Sprintf("command-effect/%s/%s", class, cell.Label)
			valErr := surface.ValidateOperation(op.bound)
			reject := toolrejection.AsToolReject(valErr)
			if reject == nil || reject.Code != policycode.CommandEffectNotAllowed {
				continue
			}
			if cell.Role == "worker" {
				reject.Data[commandsurface.RejectWorkerLeg] = true
			}
			obs := h.ObserveRejectedTool(ctx, cell, "command", nil, reject)
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Body == "" {
				faults[i] = fmt.Errorf("%s: the refusal lost its text: %+v", label, obs)
				return nil
			}
			if causeErr := checkRenderedRefusalCause(label, cell, reject, obs.Body); causeErr != nil {
				faults[i] = causeErr
				return nil
			}
			if other, same := bodies[obs.Body]; same {
				faults[i] = fmt.Errorf("%s: reads the same as the refusal of %s: %s", label, other, obs.Body)
				return nil
			}
			bodies[obs.Body] = class
			refused[i][class] = true
			if cause, _ := reject.Data[commandsurface.RejectRefusalCause].(string); cause != "" {
				seenCauses[i][cause] = true
			}
			part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)

			// Exercise started_in_ask_mode: an Ask-launched invocation after the session switched to Agent mode.
			if cause, _ := reject.Data[commandsurface.RejectRefusalCause].(string); cause == string(toolrejection.RefusalCauseAskMode) {
				upgraded := reject.Clone()
				tc := tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "sess-upgraded"},
					Source:   tools.InvocationSource{AskMode: true},
				}
				upCtx := hostctx.WithRoundMode(ctx, "sess-upgraded", api.SessionModeAgent)
				upCause, upErr := tools.AskModeRefusalCause(upCtx, tc, nil)
				if upErr != nil {
					faults[i] = fmt.Errorf("%s/started-in-ask: %w", label, upErr)
					return nil
				}
				upgraded.Data[commandsurface.RejectRefusalCause] = string(upCause)
				upObs := h.ObserveRejectedTool(ctx, cell, "command", nil, upgraded)
				if upObs.Kind != oarproducers.RefusalDeliveryPolicyRule || upObs.Body == "" {
					faults[i] = fmt.Errorf("%s/started-in-ask: lost text: %+v", label, upObs)
					return nil
				}
				if causeErr := checkRenderedRefusalCause(label+"/started-in-ask", cell, upgraded, upObs.Body); causeErr != nil {
					faults[i] = causeErr
					return nil
				}
				seenCauses[i][string(upCause)] = true
			}
		}
		// Exercise AdmitTerminalProgram for cells that do not hold external_exec.
		if !cell.Auth.Reader.Held()[toolcontract.ReachCommandExternalExec] {
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "term-sess"},
				Turn:     tools.InvocationTurn{TurnSurfaceID: cell.SurfaceID},
				Source:   tools.InvocationSource{AskMode: cell.Mode == api.SessionModeAsk},
			}
			termRej, termErr := exec.Metadata.AdmitTerminalProgram(ctx, "terminal_open", cell.ProfileID, tc)
			if termErr != nil {
				faults[i] = fmt.Errorf("%s/terminal_open: %w", cell.Label, termErr)
				return nil
			}
			if termRej != nil && termRej.Code == policycode.CommandEffectNotAllowed {
				if cell.Role == "worker" {
					termRej.Data[commandsurface.RejectWorkerLeg] = true
				}
				termObs := h.ObserveRejectedTool(ctx, cell, "terminal_open", nil, termRej)
				if termObs.Kind != oarproducers.RefusalDeliveryPolicyRule || termObs.Body == "" {
					faults[i] = fmt.Errorf("%s/terminal_open: lost text: %+v", cell.Label, termObs)
					return nil
				}
				if causeErr := checkRenderedRefusalCause(cell.Label+"/terminal_open", cell, termRej, termObs.Body); causeErr != nil {
					faults[i] = causeErr
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for class := range commandEffectMarks {
		found := false
		for i := range refused {
			found = found || refused[i][class]
		}
		if !found {
			faults = append(faults, fmt.Errorf("no cell refuses %s", class))
		}
	}
	return errors.Join(faults...)
}
