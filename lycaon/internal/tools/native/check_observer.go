package native

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/promptattach/docext"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// CheckObserver answers progress objectives from evidence the host reads, not
// from a command the check runs.
type CheckObserver struct {
	Progress     progress.Store
	Inputs       ExecutionRevisions
	ChildReceipt func(context.Context, string, string, string) (invocation.VerificationChild, error)
}

// ObserveCheck measures the objective's artifact, or judges an earlier
// execution of this turn, with a note of what a person or model saw in it.
func (t *CheckObserver) ObserveCheck(ctx context.Context, tc tools.ToolContext, resolved objective.ResolvedObjective, execution, note string) (commandprogram.CheckObservation, error) {
	declared := resolved.Objective
	switch {
	case execution == "":
		return t.measurePages(ctx, tc, resolved)
	case note == "":
		return t.observeExecution(ctx, tc, resolved, execution)
	}
	if t.ChildReceipt == nil || utf8.RuneCountInString(note) > maxInspectionNote {
		return commandprogram.CheckObservation{}, fmt.Errorf("an inspection note has at most %d characters", maxInspectionNote)
	}
	child, err := t.readChild(ctx, declared, execution)
	if err != nil {
		return commandprogram.CheckObservation{}, err
	}
	if child.StartedAt.Before(resolved.DeclaredAt) {
		return commandprogram.CheckObservation{}, errors.New("the execution started before the check was declared")
	}
	return t.publish(ctx, declared.Artifact, progress.VerificationObservation{CheckID: resolved.CheckID, Objective: declared, ReceiptID: execution, Method: progress.VerificationMethodManualInspection, InspectionNote: note})
}

const maxInspectionNote = 256

func (t *CheckObserver) readChild(ctx context.Context, o progress.VerificationObjective, id string) (invocation.VerificationChild, error) {
	child, err := t.ChildReceipt(ctx, o.SessionID, o.TurnID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return child, errors.New("no completed execution of this turn has that ID")
	}
	return child, err
}

func (t *CheckObserver) measurePages(ctx context.Context, tc tools.ToolContext, resolved objective.ResolvedObjective) (commandprogram.CheckObservation, error) {
	o := resolved.Objective
	var none commandprogram.CheckObservation
	bounds := promptattach.Active().DocumentBounds()
	if err := bounds.Validate(); err != nil {
		return none, err
	}
	stream, err := t.Inputs.OpenNamedStream(ctx, tc, o.Artifact.Identity, bounds.MaxBodyBytes)
	if err != nil {
		return none, err
	}
	defer func() { _ = stream.Reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(stream.Reader, bounds.MaxBodyBytes+1))
	if err != nil {
		return none, err
	}
	if int64(len(data)) > bounds.MaxBodyBytes || !bytes.HasPrefix(data, []byte("%PDF-")) {
		return none, errors.New("the declared file is not a PDF the host can measure")
	}
	actual := o.Artifact
	actual.Version = stream.Revision.ContentSHA256
	check := progress.VerificationObservation{CheckID: resolved.CheckID, ReceiptID: tc.Identity.ToolCallID, Objective: o, Method: progress.VerificationMethodStructuralPDF}
	if actual == o.Artifact {
		result, err := docext.New(bounds).Extract(ctx, docext.Request{Filename: o.Artifact.Identity, MIME: "application/pdf", Bytes: data})
		if err != nil {
			return none, err
		}
		check.Executed = true
		check.Count = result.UnitCount
	}
	if err := t.Inputs.Verify(ctx, tc, stream.Revision); err != nil {
		return none, err
	}
	return t.publish(ctx, actual, check)
}

func (t *CheckObserver) publish(ctx context.Context, actual progress.VerificationArtifact, check progress.VerificationObservation) (commandprogram.CheckObservation, error) {
	var none commandprogram.CheckObservation
	applied, err := t.Progress.Apply(ctx, check.Objective.SessionID, progress.Mutation{}, progress.ApplyOptions{CurrentArtifact: actual, Observation: &check})
	if err != nil {
		return none, err
	}
	observed := applied.ObservedCheck
	raw, err := literaljson.Marshal(struct {
		CheckID uint64 `json:"check_id"`
		// SupersededBy is set when the item has another check by now, which
		// this result does not decide.
		SupersededBy uint64 `json:"superseded_by,omitempty"`
		*progress.VerificationRecord
	}{observed.Record.CheckID, observed.SupersededBy, observed.Record})
	return commandprogram.CheckObservation{Text: string(raw), Passed: observed.Record.Decision.Status == api.VerificationDecisionVerified}, err
}

func (t *CheckObserver) observeExecution(ctx context.Context, tc tools.ToolContext, resolved objective.ResolvedObjective, id string) (commandprogram.CheckObservation, error) {
	o, declared := resolved.Objective, resolved.DeclaredAt
	var none commandprogram.CheckObservation
	if t.ChildReceipt == nil || o.Predicate.Kind != progress.VerificationPredicateExitStatus || o.Artifact.Kind != progress.VerificationArtifactFile {
		return none, errors.New("an execution answers a file's exit status check; add --inspection-note to record what was seen in it")
	}
	receipt, err := t.readChild(ctx, o, id)
	if err != nil {
		return none, err
	}
	if declared.IsZero() || receipt.StartedAt.Before(declared) || receipt.Selector != o.Predicate.Selector {
		return none, errors.New("the execution is not the declared check, or started before it was declared")
	}
	stream, err := t.Inputs.OpenNamedStream(ctx, tc, o.Artifact.Identity, 0)
	if err != nil {
		return none, err
	}
	defer func() { _ = stream.Reader.Close() }()
	current := stream.Revision
	actual := o.Artifact
	actual.Version = current.ContentSHA256
	check := progress.VerificationObservation{CheckID: resolved.CheckID, Objective: o, ReceiptID: id, Method: progress.VerificationMethodChildExit, Selector: receipt.Selector}
	for _, input := range receipt.Inputs {
		if input.Role == toolcontract.SourceRevision && input.Path == current.Path && input.RootID == current.RootID && input.ContentSHA256 != "" && input.ContentSHA256 == o.Artifact.Version && input.Representation == current.Representation {
			check.Executed = true
			check.Observed = strconv.Itoa(receipt.Status)
			break
		}
	}
	return t.publish(ctx, actual, check)
}
