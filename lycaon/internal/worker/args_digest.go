package worker

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
)

func taskToolArgsDigest(args map[string]any, tctx tools.ToolContext) (string, error) {
	canonical := struct {
		SessionID    string         `json:"session_id"`
		ProjectID    string         `json:"project_id"`
		ActiveRootID string         `json:"active_root_id"`
		Args         map[string]any `json:"args"`
	}{
		SessionID: strings.TrimSpace(tctx.Identity.SessionID), ProjectID: strings.TrimSpace(tctx.Identity.ProjectID),
		ActiveRootID: strings.TrimSpace(tctx.Source.ActiveRootID), Args: args,
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("encode task arguments: %w", err)
	}
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("%x", digest[:]), nil
}

func instructArgsDigest(args map[string]any, tctx tools.ToolContext) (string, error) {
	raw, err := json.Marshal(struct {
		Tool      string         `json:"tool"`
		SessionID string         `json:"session_id"`
		Args      map[string]any `json:"args"`
	}{InstructWorkerTool, strings.TrimSpace(tctx.Identity.SessionID), args})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum[:]), nil
}
