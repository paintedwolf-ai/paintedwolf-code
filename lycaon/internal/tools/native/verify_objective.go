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
	"github.com/lycaon/lycaon/internal/tools/surveyjson"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func (t *VerifyTool) verifyObjective(ctx context.Context, id string, args map[string]any, tc tools.ToolContext) (string, error) {
	if t.Progress == nil || t.RootSession == nil || tc.Identity.SessionID == "" || tc.Identity.ToolCallID == "" {
		return "", fmt.Errorf("verification requires a scoped tool invocation")
	}
	session := t.RootSession(ctx, tc.Identity.SessionID)
	if session != tc.Identity.SessionID {
		return "", fmt.Errorf("verification objective belongs to another session")
	}
	snap, err := t.Progress.Snapshot(ctx, session)
	if err != nil {
		return "", err
	}
	var objective progress.VerificationObjective
	var declared time.Time
	for _, r := range snap.Rows {
		if r.ID == id && r.Verification != nil {
			objective = r.Verification.Objective
			declared = r.Verification.DeclaredAt
			break
		}
	}
	if objective.ItemID == "" || objective.TurnID != tc.Turn.UserIntentID {
		return "", fmt.Errorf("verification objective is unavailable in this turn")
	}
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
			if child.StartedAt.Before(declared) {
				return "", fmt.Errorf("receipt predates objective")
			}
			return t.publishVerification(ctx, objective.Artifact, progress.VerificationObservation{Objective: objective, ReceiptID: ref, Method: progress.VerificationMethodManualInspection, InspectionNote: note})
		}
		return t.verifyChild(ctx, tc, objective, declared, ref)
	}
	if source, ok := args["command"].(string); ok && source != "" && objective.Predicate.Checker != "" {
		return t.runObjectiveChecker(ctx, tc, objective, declared, args, source)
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
	check := progress.VerificationObservation{ReceiptID: tc.Identity.ToolCallID, Objective: objective, Method: progress.VerificationMethodStructuralPDF}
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
	for _, r := range applied.Snapshot.Rows {
		if r.ID == check.Objective.ItemID {
			raw, err := surveyjson.Marshal(r.Verification)
			return string(raw), err
		}
	}
	return "", fmt.Errorf("verified item disappeared during publication")
}

func (t *VerifyTool) verifyChild(ctx context.Context, tc tools.ToolContext, o progress.VerificationObjective, declared time.Time, id string) (string, error) {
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
	check := progress.VerificationObservation{Objective: o, ReceiptID: id, Method: progress.VerificationMethodChildExit, Selector: receipt.Selector}
	for _, input := range receipt.Inputs {
		if input.Role == toolcontract.SourceRevision && input.Path == current.Path && input.RootID == current.RootID && input.ContentSHA256 != "" && input.ContentSHA256 == o.Artifact.Version && input.Representation == current.Representation {
			check.Executed = true
			check.Observed = strconv.Itoa(receipt.Status)
			break
		}
	}
	return t.publishVerification(ctx, actual, check)
}
