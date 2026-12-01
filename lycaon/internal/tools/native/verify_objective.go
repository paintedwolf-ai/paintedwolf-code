package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/promptattach/docext"
	"github.com/lycaon/lycaon/internal/tools"
	"io"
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
	for _, r := range snap.Rows {
		if r.ID == id && r.Verification != nil {
			objective = r.Verification.Objective
			break
		}
	}
	if objective.ItemID == "" || objective.TurnID != tc.Turn.UserIntentID {
		return "", fmt.Errorf("verification objective is unavailable in this turn")
	}
	if objective.Predicate.Kind != "page_count" {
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
	defer stream.Reader.Close()
	data, err := io.ReadAll(io.LimitReader(stream.Reader, bounds.MaxBodyBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > bounds.MaxBodyBytes || !bytes.HasPrefix(data, []byte("%PDF-")) {
		return "", fmt.Errorf("bounded PDF source required")
	}
	actual := objective.Artifact
	actual.Version = stream.Revision.ContentSHA256
	check := progress.VerificationObservation{ReceiptID: tc.Identity.ToolCallID, Objective: objective, Method: "structural_pdf"}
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
	applied, err := t.Progress.Apply(ctx, session, progress.Mutation{}, progress.ApplyOptions{CurrentArtifact: actual, Observation: &check})
	if err != nil {
		return "", err
	}
	for _, r := range applied.Snapshot.Rows {
		if r.ID == id {
			raw, err := json.Marshal(r.Verification)
			return string(raw), err
		}
	}
	return "", fmt.Errorf("verified item disappeared during publication")
}
