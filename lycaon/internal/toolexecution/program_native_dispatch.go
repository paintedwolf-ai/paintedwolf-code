package toolexecution

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/errornode"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsecrets"
)

// ProgramProgressFacts reads live state from the existing session/workflow owner.
type ProgramProgressFacts interface {
	ProgramProgressState(context.Context, string) (progress.PrerequisiteState, error)
}

// NativeInvocationResult preserves reached execution separately from mutations.
// An invoked read can report EffectNone; it still forbids claiming zero execution.
type NativeInvocationResult struct {
	OwnerInvoked bool
	HostStop     *guidance.Refusal
	Producer     toolcontract.ProducerResult
}

func (r NativeInvocationResult) Outcome() commandprogram.CallOutcome {
	return commandprogram.CallOutcome{Producer: r.Producer, HostStop: r.HostStop.Code()}
}

// NativeAdmissionObserver records a child's admission transitions.
type NativeAdmissionObserver interface {
	BeforeNativeOwner(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error
	BeforeNativeApprovalWait(context.Context, toolcontract.BoundOperation, string)
}

// PreparedNativeEffect binds actual reviewed/resolved inputs into one complete
// typed owner operation. Preparation parses/binds only; it performs no program
// mutation, external launch or egress. Embedded programs are classified here.
type PreparedNativeEffect struct {
	Operation toolcontract.BoundOperation
	// CheckAdmission validates reviewed inputs without touching owner data.
	CheckAdmission func(context.Context) error
	InvokeOwner    func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error)
	// DisclosedArgv is the one concrete source-disclosure transition. The
	// source was admitted for reading; newly parsed path targets still require
	// their own boundary before this owner can run.
	DisclosedArgv *commandprogram.ArgvReview
}

// NativeEffect binds one reached operation to its immutable review projection.
// PrepareReviewed decodes actual reviewed/resolved values into the existing typed
// operation. It must not reuse the adapter's stale pre-review input. Streams are
// handed to the owner only once admission has reached it.
type NativeEffect struct {
	Inspection        toolcontract.OperationInspectionProjector
	Operation         toolcontract.BoundOperation
	Stage             toolcontract.ExecutionStage
	Arguments         map[string]any
	Argv              *commandprogram.ArgvReview
	Streams           commandprogram.Streams
	CheckOutputs      func(context.Context) error
	Check             bool // a verify judges the stage
	PrepareReviewed   func(context.Context, map[string]any, tools.ToolContext) (PreparedNativeEffect, error)
	ValidateCandidate func(ctx context.Context, argv []string) (toolcontract.BoundOperation, commandprogram.ArgvReview, []string, bool)
	ManagedWrite      *tools.FileSecretWriteRequest
	// PlacesSecrets says that the owner only places the secrets among its words.
	PlacesSecrets bool
	// SecretWriteTools are the older writing tools whose explicit denial also
	// covers this write of a secret.
	SecretWriteTools []string
	TextPlace        secretcap.TextPlace
}

// sessionScopeRefusal refuses an operation outside its declared session scope.
func sessionScopeRefusal(contract toolcontract.Contract, operation string, workerChild bool) error {
	if contract.AdmitsSession(workerChild) {
		return nil
	}
	if contract.SessionScope == toolcontract.SessionScopeAddressed {
		return &toolrejection.ToolReject{Code: policycode.OperationAddressedSessionOnly, Data: map[string]any{"tool": operation}}
	}
	return fmt.Errorf("native operation is outside its declared session scope")
}

// InvokeNative is reached-effect admission, not an interpreter or JSON tool call.
// The introducing entry validates the complete syntax/progress envelope first.
// A held review keeps the same child identity; a fresh invocation uses a new one.
//
//nolint:funlen // Linear reached-effect admission, review, and receipt settlement pipeline.
func (e *Executor) InvokeNative(ctx context.Context, frame ProgramFrame, surface ProgramSurface, admission *toolcontract.ProgramMemory, progressFacts ProgramProgressFacts, observer NativeAdmissionObserver, effect NativeEffect, tc tools.ToolContext) (result NativeInvocationResult, err error) {
	ctx, socketScope := socketref.WithScope(ctx)
	defer socketScope.Close()
	end, err := frame.beginUse()
	if err != nil {
		return result, err
	}
	defer end()
	bound := effect.Operation
	definition, invocation := bound.Definition(), bound.Invocation()
	facts := definition.ReadOnlyFacts()
	boundaryStarted := false
	ownerStarted := false
	defer func() {
		if !ownerStarted && result.Producer.Terminal == "" {
			// A resource limit met before the owner starts refuses the stage.
			err = tools.CommandResourceRejection(err)
		}
		// Admission checks supply their own attribution, which can be shared across producers.
		if result.Producer.Terminal == "" || (ownerStarted && result.Producer.Terminal == toolcontract.ProducerRefused) {
			err = enrichNativeEffectRejection(ctx, surface, effect, tc, completeNativeRejection(bound, err))
		}
		if !ownerStarted && result.Producer.Terminal == "" {
			certainty := toolcontract.EffectNone
			if boundaryStarted {
				certainty = toolcontract.EffectUnknown
			}
			result.Producer = nativeAdmissionFailure(err, certainty)
		}
	}()
	if e == nil || observer == nil || effect.PrepareReviewed == nil || tc.Identity.Agent == "" || tc.Identity.Agent != surface.profile {
		return result, fmt.Errorf("native admission requires executor, owner and captured profile")
	}
	if err := surface.ValidateOperation(bound); err != nil {
		return result, err
	}
	if len(effect.SecretWriteTools) > 0 {
		if err := checkSecretWriteDenials(ctx, e.Metadata, surface.profile, bound, effect.SecretWriteTools); err != nil {
			return result, err
		}
	}
	if effect.Stage.ExecutionID != invocation.Identity.ExecutionID || effect.Stage.OperationID != facts.Identity || len(effect.Stage.Argv) == 0 || !stageMatchesOperation(bound, effect.Stage.Argv) {
		return result, fmt.Errorf("native stage does not match bound operation")
	}
	program := tc.Effects.Out
	tc, err = frame.ChildContext(ctx, definition, invocation, tc)
	if err != nil {
		return result, err
	}
	tc.Invocation.Check, tc.Invocation.TextPlace = effect.Check, effect.TextPlace
	for _, grant := range tc.Socket.SocketGrants {
		_ = socketref.RetainForInvocation(ctx, grant.Binding)
	}
	child := &tools.ToolInvocationOut{}
	tc.Effects.Out = child
	defer func() {
		scope := tools.MergeStageOK
		if err != nil {
			scope = tools.MergeStageFailed
		}
		program.MergeChild(context.WithoutCancel(ctx), child, scope)
		if err == nil {
			for _, end := range child.TakeShownEnds() {
				cmp.Or(tools.ResultOf(ctx), program).AddShownEnd(end)
			}
		}
		_ = child.CloseChangedFilesSpool()
	}()
	tc.Effects.CheckMutationProgress = func(ctx context.Context, rootID, path string) error {
		return CheckReachedMutationProgress(ctx, progressFacts, definition, invocation, rootID, path)
	}
	if err := sessionScopeRefusal(facts.Contract, facts.Identity, tc.Identity.ParentSessionID != ""); err != nil {
		return result, err
	}
	if err := tc.CheckScopePolicy(ctx, invocation.Scope.RootID, invocation.Scope.Directory, nativePolicyMutation(bound)); err != nil {
		return result, err
	}
	values := effect.Arguments
	if effect.Argv != nil {
		argv := effect.Argv.Arguments()
		if len(values) == 0 {
			values = argv
		} else {
			merged := make(map[string]any, len(values)+len(argv))
			for k, v := range values {
				merged[k] = v
			}
			for k, v := range argv {
				merged[k] = v
			}
			values = merged
		}
	}
	arguments, err := prepareNativeArguments(ctx, admission, values)
	if err != nil {
		return result, err
	}
	defer arguments.close()
	stages, err := PrepareNativeStages(ctx, admission, []toolcontract.ExecutionStage{effect.Stage})
	if err != nil {
		return result, err
	}
	defer stages.Close()
	projection, err := stages.PolicyContext(platform.PolicyContext{})
	if err != nil {
		return result, err
	}
	tc.Invocation.NativeOperation, tc.Invocation.NativeStages = &bound, projection.BoundStages
	tc.Files.AdoptProgramReads("", tc.ReadUse())
	tc.Invocation.NativeReview = hitl.NewNativeActionReview(ctx, admission, effect.Inspection)
	defer tc.Invocation.NativeReview.Close()
	ctx = invocationContext(ctx, tc)
	ctx, observation, releaseObservation, err := prepareProgramPolicyObservation(ctx, frame, admission, tc, &bound)
	if err != nil {
		return result, err
	}
	defer releaseObservation()
	tc.Invocation.SubmittedCommand = commandsurface.PrimaryCommandLine(observation.submitted, nil)
	if err := checkLiveProgramProgress(ctx, progressFacts, bound); err != nil {
		return result, err
	}
	if reject := capabilityrequest.ValidateCapabilityContract(facts.Identity, facts.Contract, arguments.values); reject != nil {
		return result, reject
	}
	if err := validateNativeArguments(facts, effect.Argv, arguments.values, tc); err != nil {
		return result, err
	}
	tc.Invocation.DeferredManagedWrite, tc.Invocation.PlacesSecrets = effect.ManagedWrite, effect.PlacesSecrets
	if effect.ManagedWrite == nil && !effect.PlacesSecrets {
		if err := validateNativeSecretSlotsDetailed(facts, effect.Argv, arguments.values); err != nil {
			return result, err
		}
	}
	// The external operation is bound to the command owner. Retain the
	// entry's validated recipients only when this launch consumes a reference.
	if toolcontract.IsExternalLaunchForm(bound.Command()) {
		if _, hasRaw := arguments.values["secret_use"]; hasRaw {
			secretUse, err := parseSecretUse(facts.Identity, facts.Contract, arguments.values)
			if err != nil {
				return result, err
			}
			ctx = withSecretUse(ctx, secretUse)
		} else if !secretcap.ReferenceUseInSlots(arguments.values, []string{"argument_values", "environment_values"}).Complete {
			ctx = withSecretUse(ctx, nil)
		}
	} else {
		ctx = withSecretUse(ctx, nil)
	}
	defer func() { tc.Effects.Secrets.Finish(ctx) }()
	var firstWait sync.Once
	ctx = hitl.WithCheckpointWaitNotification(ctx, func(ctx context.Context, checkpointID string) {
		firstWait.Do(func() { observer.BeforeNativeApprovalWait(ctx, effect.Operation, checkpointID) })
	})
	boundaryStarted = true
	ctx = egressgate.WithReviewedRecipients(ctx)
	tc.Invocation.PathArguments = e.Metadata.registry.ApprovalPathArguments(facts.Identity, nil)
	canonical, tc, boundaryApproved, err := e.applyPreInvokeBoundary(ctx, facts.Identity, surface.profile, arguments.values, tc)
	if err != nil {
		return result, err
	}
	reviewedArguments, reviewed, err := admitReviewedOperationInputs(ctx, admission, canonical)
	if err != nil {
		return result, err
	}
	defer reviewedArguments.close()
	priorReview, reviewErr := tc.Invocation.NativeInputs.Reviewed()
	if reviewErr != nil {
		return result, reviewErr
	}
	if priorReview != reviewed {
		return result, fmt.Errorf("native reviewed inputs changed after approval boundary")
	}
	canonical = reviewedArguments.values
	tc.Invocation.ArgsDigest = reviewed.ArgumentsDigest()
	ctx, resolved, err := e.prepareOwnerDispatch(ctx, facts.Identity, surface.profile, canonical, &tc, observation)
	if err != nil {
		return result, err
	}
	if err := e.recheckNativeOwnerAdmission(ctx, frame, surface.profile, bound, progressFacts, tc); err != nil {
		return result, err
	}
	prepared, err := effect.PrepareReviewed(ctx, resolved, tc)
	if err != nil {
		return result, err
	}
	if disclosed := prepared.DisclosedArgv; disclosed != nil {
		if prepared.InvokeOwner != nil || prepared.Operation.Definition().Digest() != definition.Digest() || prepared.Operation.Invocation() != invocation || prepared.Operation.Command() != bound.Command() {
			return result, fmt.Errorf("native source disclosure changed operation attribution")
		}
		if err := surface.ValidateOperation(prepared.Operation); err != nil {
			return result, err
		}
		bound = prepared.Operation
		tc.Invocation.NativeOperation = &bound
		expanded := make(map[string]any, len(effect.Arguments)+len(disclosed.Arguments()))
		for key, value := range effect.Arguments {
			expanded[key] = value
		}
		for key, value := range disclosed.Arguments() {
			expanded[key] = value
		}
		nextArguments, prepErr := prepareNativeArguments(ctx, admission, expanded)
		if prepErr != nil {
			return result, prepErr
		}
		defer nextArguments.close()
		if err := validateNativeArguments(facts, disclosed, nextArguments.values, tc); err != nil {
			return result, err
		}
		tc.Effects.CanonicalArgs = nextArguments.values
		canonical, tc, boundaryApproved, err = e.applyPreInvokeBoundary(ctx, facts.Identity, surface.profile, nextArguments.values, tc)
		if err != nil {
			return result, err
		}
		nextReviewedArguments, nextReviewed, reviewErr := admitReviewedOperationInputs(ctx, admission, canonical)
		if reviewErr != nil {
			return result, reviewErr
		}
		defer nextReviewedArguments.close()
		prior, priorErr := tc.Invocation.NativeInputs.Reviewed()
		if priorErr != nil {
			return result, priorErr
		}
		if prior != nextReviewed {
			return result, fmt.Errorf("disclosed native inputs changed after approval boundary")
		}
		canonical = nextReviewedArguments.values
		reviewed = nextReviewed
		tc.Invocation.ArgsDigest = nextReviewed.ArgumentsDigest()
		ctx, resolved, err = e.prepareOwnerDispatch(ctx, facts.Identity, surface.profile, canonical, &tc, observation)
		if err != nil {
			return result, err
		}
		if err := e.recheckNativeOwnerAdmission(ctx, frame, surface.profile, bound, progressFacts, tc); err != nil {
			return result, err
		}
		prepared, err = effect.PrepareReviewed(ctx, resolved, tc)
		if err != nil {
			return result, err
		}
		if prepared.DisclosedArgv != nil {
			return result, fmt.Errorf("native source disclosure repeated after approval")
		}
	}
	if prepared.InvokeOwner == nil || prepared.Operation.Definition().Digest() != definition.Digest() || prepared.Operation.Invocation() != invocation || prepared.Operation.Command() != bound.Command() {
		return result, fmt.Errorf("reviewed native binding changed operation attribution")
	}
	bound = prepared.Operation
	tc.Invocation.NativeOperation = &bound
	if err := e.recheckNativeOwnerAdmission(ctx, frame, surface.profile, bound, progressFacts, tc); err != nil {
		return result, err
	}
	ctx = hitl.WithCheckpointWaitNotification(ctx, nil)
	for _, check := range []func(context.Context) error{prepared.CheckAdmission, effect.CheckOutputs} {
		if check == nil {
			continue
		}
		if err := check(ctx); err != nil {
			result.Producer = nativeAdmissionFailure(err, toolcontract.EffectNone)
			return result, err
		}
	}
	if err := observer.BeforeNativeOwner(ctx, bound, tc.Identity.ToolCallID, reviewed); err != nil {
		return result, err
	}
	// Recorder calls may yield. Re-evaluate current policy and admission after
	// the marker; the marker does not grant permission or keep a closed frame executable.
	if err := e.recheckNativeOwnerAdmission(ctx, frame, surface.profile, bound, progressFacts, tc); err != nil {
		return result, err
	}
	canonical, err = e.applyPreInvokePolicy(ctx, facts.Identity, surface.profile, canonical, &tc, e.Boundary.actionConfineRequest(ctx, tc), boundaryApproved)
	if err != nil {
		return result, err
	}
	postReview, postReviewed, err := admitReviewedOperationInputs(ctx, admission, canonical)
	if err != nil {
		return result, err
	}
	postReview.close()
	if postReviewed != reviewed {
		return result, fmt.Errorf("native reviewed inputs changed after approval boundary")
	}
	if err := e.recheckNativeOwnerAdmission(ctx, frame, surface.profile, bound, progressFacts, tc); err != nil {
		return result, err
	}
	if effect.ManagedWrite != nil || effect.PlacesSecrets {
		tc.Effects.ResolveFileSecretWrite = managedFileWriteResolver(e.Secrets)
	}
	if toolcontract.IsExternalLaunchForm(bound.Command()) {
		tc.Effects.ResolveInputSecrets = e.Secrets.inputSecrets(facts.Identity)
	}
	ownerStarted, result.OwnerInvoked = true, true
	result.Producer, err = prepared.InvokeOwner(ctx, tc, effect.Streams)
	err = toolsecrets.ReferenceEchoesInError(tc.Effects.Secrets, err)
	if invalid := result.Producer.Validate(); invalid != nil {
		return result, errors.Join(err, invalid)
	}
	rejected := toolrejection.AsToolReject(err)
	if rejected != nil && (!ownerStarted || result.Producer.Terminal == toolcontract.ProducerRefused) {
		rejected = toolrejection.CompleteFailureMetadata(rejected, facts.Identity, facts.Contract.Owner)
		if prior, ok := guidance.RefusalFromError(err); ok && prior.Copy != nil && prior.Code() == rejected.Code {
			err = toolrejection.Restate(err, rejected)
		} else {
			err = e.Rejections.settleReject(ctx, facts.Identity, surface.profile, canonical, rejected)
		}
	}
	// A checkpoint can be denied even when the process succeeds. Keep that
	// decision separate from producer settlement and first in the error chain.
	if e.Rejections.takeCapabilityDenial(tc.Identity.SessionID, tc.Identity.ToolCallID, tc.EffectActionID()) {
		// The HTTP utility already stopped for this denied destination.
		// Preserve its status and the host facts attached to the refusal.
		if result.Producer.Terminal == toolcontract.ProducerRefused && result.Producer.Status != 0 &&
			result.Producer.StopCode == policycode.HttpRequestHostDenied && rejected != nil && rejected.Code == result.Producer.StopCode {
			return result, err
		}
		result.HostStop = e.Approvals.approvalRefusal(policycode.ApprovalDenied)
		err = errors.Join(result.HostStop, err)
	}
	return result, err
}

func checkLiveProgramProgress(ctx context.Context, provider ProgramProgressFacts, bound toolcontract.BoundOperation) error {
	// Redirect progress checks use the resolved destination root.
	if bound.Publication() == toolcontract.RedirectPublication {
		return nil
	}
	if provider == nil {
		return fmt.Errorf("native admission requires current progress facts")
	}
	definition, invocation := bound.Definition(), bound.Invocation()
	state, err := provider.ProgramProgressState(ctx, invocation.SessionID)
	if err != nil {
		return err
	}
	return CheckOperationProgressState(definition, invocation, state)
}

func nativeAdmissionFailure(err error, certainty toolcontract.EffectCertainty) toolcontract.ProducerResult {
	// A direct refusal carries the pre-effect decision of this stage only.
	// Do not infer certainty from one member of a joined error.
	if direct := errornode.Direct[*toolrejection.ToolReject](err); direct != nil && direct.BeforeEffect {
		certainty = toolcontract.EffectNone
	}
	result := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: certainty}
	if rejected := toolrejection.AsToolReject(err); rejected != nil {
		result.Terminal, result.StopCode = toolcontract.ProducerRefused, rejected.Code
	}
	if refusal, ok := guidance.RefusalFromError(err); ok {
		result.Terminal, result.StopCode = toolcontract.ProducerRefused, refusal.Code()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		result.Terminal = toolcontract.ProducerInterrupted
	}
	return result
}

func stageMatchesOperation(bound toolcontract.BoundOperation, argv []string) bool {
	if bound.Publication() != toolcontract.NoPublication {
		return len(argv) == 2 && argv[0] == bound.Command() && argv[1] != ""
	}
	return stageMatchesCommand(bound.Command(), bound.Definition().ReadOnlyFacts().Commands, argv)
}

// stageMatchesCommand checks the stage against its catalog command. A confined
// external launch runs the launched program's own argv, so its stage starts
// with that program rather than the external selector.
func stageMatchesCommand(command string, commands []toolcontract.CommandSpecification, argv []string) bool {
	if toolcontract.IsExternalLaunchForm(command) {
		return len(argv) > 0 && argv[0] != ""
	}
	for _, spec := range commands {
		if spec.Name != command {
			continue
		}
		for _, name := range append([]string{spec.Name}, spec.Aliases...) {
			if nativeCommandPrefix(spec, name, argv) {
				return true
			}
		}
	}
	return false
}

// Command prefixes come from the immutable catalog, never parsed command prose.
// A subcommand form admits its declared global options before the subcommand.
func nativeCommandPrefix(spec toolcontract.CommandSpecification, command string, argv []string) bool {
	parts := strings.Split(command, " ")
	if len(argv) < len(parts) || len(parts) == 0 || parts[0] == "" || argv[0] != parts[0] {
		return false
	}
	idx := 1
	if len(parts) > 1 {
		idx += spec.GlobalOptionWords(argv[1:])
	}
	if len(argv)-idx < len(parts)-1 {
		return false
	}
	for i, part := range parts[1:] {
		if part == "" || argv[idx+i] != part {
			return false
		}
	}
	return true
}

// Reached input preparation and durable recording may both yield to held work.
// Each resume uses fresh profile/root/progress authority for the same immutable
// operation. Domain owners still perform their own effect-boundary checks.
func (e *Executor) recheckNativeOwnerAdmission(ctx context.Context, frame ProgramFrame, profile string, bound toolcontract.BoundOperation, progressFacts ProgramProgressFacts, tc tools.ToolContext) error {
	definition, invocation := bound.Definition(), bound.Invocation()
	current, err := e.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{
		ProfileID:          profile,
		SurfaceID:          tc.Turn.TurnSurfaceID,
		WorkflowPhase:      tc.Turn.WorkflowPhase,
		LaterPhaseSurfaces: tc.Turn.LaterPhaseSurfaces,
	}, []toolcontract.OperationDefinition{definition})
	if err != nil {
		return err
	}
	if err := current.ValidateOperation(bound); err != nil {
		return err
	}
	if err := frame.validateHostContext(ctx, tc); err != nil {
		return err
	}
	if err := frame.validateScope(invocation.Scope, tc); err != nil {
		return err
	}
	if err := tc.CheckScopePolicy(ctx, invocation.Scope.RootID, invocation.Scope.Directory, nativePolicyMutation(bound)); err != nil {
		return err
	}
	return checkLiveProgramProgress(ctx, progressFacts, bound)
}

func nativePolicyMutation(bound toolcontract.BoundOperation) bool {
	classes := bound.Effects().Classes()
	return slices.Contains(classes, toolcontract.CommandMutation) || slices.Contains(classes, toolcontract.CommandExternalExec)
}

// validateNativeArguments checks structured native tool values against their
// schema. Catalog-bound argv is validated by its binder and carries a separate
// review record.
func validateNativeArguments(facts toolcontract.OperationFacts, argv *commandprogram.ArgvReview, values map[string]any, tc tools.ToolContext) error {
	if argv != nil {
		if argv.OperationID != facts.Identity {
			return fmt.Errorf("argv review names a different operation")
		}
		return nil
	}
	if reject := tools.ValidateCapabilityPathAuthority(values, tc.Host.SessionScratchDir, tc.Host.SessionOutputDir); reject != nil {
		return reject
	}
	var schema map[string]any
	if err := json.Unmarshal(facts.Arguments, &schema); err != nil {
		return err
	}
	if reject := tools.ValidateCallArguments(facts.Identity, values, schema, tc); reject != nil {
		return reject
	}
	return nil
}
