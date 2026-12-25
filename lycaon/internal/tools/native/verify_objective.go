package native

import (
	"bytes"
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/promptattach/docext"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/objective"
	"github.com/lycaon/lycaon/pkg/literaljson"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

func (t *VerifyTool) verifyObjective(ctx context.Context, id string, args map[string]any, tc tools.ToolContext) (string, error) {
	resolved, err := objective.Resolve(ctx, t.Progress, t.RootSession, tc, "verify", id)
	if err != nil {
		return "", err
	}
	objective := resolved.Objective
	if ref, ok := args["execution_id"].(string); ok && ref != "" {
		if _, ok := args["command"]; ok {
			return "", fmt.Errorf("an existing execution cannot start another command")
		}
		if note, ok := args["inspection_note"].(string); ok {
			note = strings.TrimSpace(note)
			if t.ChildReceipt == nil || note == "" || utf8.RuneCountInString(note) > 256 {
				return "", fmt.Errorf("manual inspection requires a scoped receipt and a concise note")
			}
			child, err := t.ChildReceipt(ctx, objective.SessionID, objective.TurnID, ref)
			if err != nil {
				return "", err
			}
			if child.StartedAt.Before(resolved.DeclaredAt) {
				return "", fmt.Errorf("receipt predates objective")
			}
			return t.publishVerification(ctx, objective.Artifact, progress.VerificationObservation{CheckID: resolved.CheckID, Objective: objective, ReceiptID: ref, Method: progress.VerificationMethodManualInspection, InspectionNote: note})
		}
		return t.verifyChild(ctx, tc, resolved, ref)
	}
	if source, ok := args["command"].(string); ok && source != "" && objective.Predicate.Checker != "" {
		return t.runObjectiveChecker(ctx, tc, resolved, args, source)
	}
	if objective.Predicate.Kind != progress.VerificationPredicatePageCount {
		return "", fmt.Errorf("objective requires a scoped %s observation", objective.Predicate.Kind)
	}
	if _, exists := args["command"]; exists {
		return "", fmt.Errorf("structural PDF measurement does not take a command")
	}
	bounds := promptattach.Active().DocumentBounds()
	if err := bounds.Validate(); err != nil {
		return "", err
	}
	stream, err := t.Inputs.OpenNamedStream(ctx, tc, objective.Artifact.Identity, bounds.MaxBodyBytes)
	if err != nil {
		return "", err
	}
	defer func() { _ = stream.Reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(stream.Reader, bounds.MaxBodyBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > bounds.MaxBodyBytes || !bytes.HasPrefix(data, []byte("%PDF-")) {
		return "", fmt.Errorf("bounded PDF source required")
	}
	actual := objective.Artifact
	actual.Version = stream.Revision.ContentSHA256
	check := progress.VerificationObservation{CheckID: resolved.CheckID, ReceiptID: tc.Identity.ToolCallID, Objective: objective, Method: progress.VerificationMethodStructuralPDF}
	if actual == objective.Artifact {
		result, err := docext.New(bounds).Extract(ctx, docext.Request{Filename: objective.Artifact.Identity, MIME: "application/pdf", Bytes: data})
		if err != nil {
			return "", err
		}
		check.Executed = true
		check.Count = result.UnitCount
	}
	if err := t.Inputs.Verify(ctx, tc, stream.Revision); err != nil {
		return "", err
	}
	return t.publishVerification(ctx, actual, check)
}

func (t *VerifyTool) publishVerification(ctx context.Context, actual progress.VerificationArtifact, check progress.VerificationObservation) (string, error) {
	applied, err := t.Progress.Apply(ctx, check.Objective.SessionID, progress.Mutation{}, progress.ApplyOptions{CurrentArtifact: actual, Observation: &check})
	if err != nil {
		return "", err
	}
	return marshalVerificationResult(applied.ObservedCheck)
}

func marshalVerificationResult(observed progress.Check) (string, error) {
	raw, err := literaljson.Marshal(struct {
		CheckID uint64 `json:"check_id"`
		// SupersededBy is set when the item has another check by now, which
		// this result does not decide.
		SupersededBy uint64 `json:"superseded_by,omitempty"`
		*progress.VerificationRecord
	}{observed.Record.CheckID, observed.SupersededBy, observed.Record})
	return string(raw), err
}

func (t *VerifyTool) verifyChild(ctx context.Context, tc tools.ToolContext, check objective.ResolvedObjective, id string) (string, error) {
	o, declared := check.Objective, check.DeclaredAt
	if t.ChildReceipt == nil || o.Predicate.Kind != progress.VerificationPredicateExitStatus || o.Artifact.Kind != progress.VerificationArtifactFile {
		return "", fmt.Errorf("child exit verification requires a versioned input file and an exit-status predicate")
	}
	receipt, err := t.ChildReceipt(ctx, o.SessionID, o.TurnID, id)
	if err != nil {
		return "", err
	}
	if declared.IsZero() || receipt.StartedAt.Before(declared) || receipt.Selector != o.Predicate.Selector {
		return "", fmt.Errorf("execution does not check this declared selector")
	}
	stream, err := t.Inputs.OpenNamedStream(ctx, tc, o.Artifact.Identity, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = stream.Reader.Close() }()
	current := stream.Revision
	actual := o.Artifact
	actual.Version = current.ContentSHA256
	observed := progress.VerificationObservation{CheckID: check.CheckID, Objective: o, ReceiptID: id, Method: progress.VerificationMethodChildExit, Selector: receipt.Selector}
	for _, input := range receipt.Inputs {
		if input.Role == toolcontract.SourceRevision && input.Path == current.Path && input.RootID == current.RootID && input.ContentSHA256 != "" && input.ContentSHA256 == o.Artifact.Version && input.Representation == current.Representation {
			observed.Executed = true
			observed.Observed = strconv.Itoa(receipt.Status)
			break
		}
	}
	return t.publishVerification(ctx, actual, observed)
}
