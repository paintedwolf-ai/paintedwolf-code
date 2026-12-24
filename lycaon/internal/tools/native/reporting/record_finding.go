package reporting

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// FindingGroundingGate audits a finding's summary/ref against the evidence ledger.
type FindingGroundingGate interface {
	AuditFinding(ctx context.Context, summary, ref string, tctx tools.ToolContext) error
}

// RecordFindingGates screens evidence before storage.
type RecordFindingGates struct{ Grounding FindingGroundingGate }

// FindingsScopeKey resolves the root session for a finding.
type FindingsScopeKey func(ctx context.Context, sessionID string) string

// FindingAuthor names who records a finding from an invocation.
func FindingAuthor(tctx tools.ToolContext) string {
	if job := strings.TrimSpace(tctx.Identity.WorkerJobID); job != "" {
		return job
	}
	return strings.TrimSpace(tctx.Identity.Agent)
}

func FindingsHandler(gates RecordFindingGates, store findings.Store, scopeKey FindingsScopeKey) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		rootSession := strings.TrimSpace(scopeKey(ctx, tctx.Identity.SessionID))
		if rootSession == "" {
			return "", fmt.Errorf("session required")
		}
		summary, _ := args["summary"].(string)
		body, _ := args["body"].(string)
		ref, _ := args["ref"].(string)
		note, err := findings.NewNote(summary, body, ref)
		if err != nil {
			var invalid *findings.InvalidError
			if errors.As(err, &invalid) {
				return "", &toolrejection.ToolReject{Code: invalid.Code, Data: invalid.Data}
			}
			return "", err
		}

		agent := FindingAuthor(tctx)
		if agent == "" {
			return "", fmt.Errorf("record_finding: actor identity required")
		}

		if gates.Grounding != nil {
			if err := gates.Grounding.AuditFinding(ctx, note.Summary, note.Ref, tctx); err != nil {
				return "", err
			}
		}
		status := "unchanged"
		appended, err := store.Append(ctx, rootSession, agent, note.Summary, note.Ref, note.Body)
		if err != nil {
			return "", fmt.Errorf("store finding: %w", err)
		}
		if appended {
			status = "appended"
		}

		raw, _ := literaljson.Marshal(map[string]any{"status": status, "kind": "note"})
		return string(raw), nil
	}
}
