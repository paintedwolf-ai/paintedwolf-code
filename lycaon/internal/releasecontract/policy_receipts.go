package releasecontract

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// Replacing a rejection's guidance does not rewrite a persisted receipt.
// Its original identity and visibility must still resolve, including on a
// subsequent upgrade where the released catalog already retired the code.
func checkPolicyReceipts(ctx context.Context, release, current releaseSource, before, after map[string]codeSignature) error {
	old, err := receiptCodes(ctx, release, before, true)
	if err != nil {
		return fmt.Errorf("released policy receipts: %w", err)
	}
	next, err := receiptCodes(ctx, current, after, false)
	if err != nil {
		return fmt.Errorf("candidate policy receipts: %w", err)
	}
	var differences []error
	for _, id := range slices.Sorted(maps.Keys(old)) {
		prior := old[id]
		got, ok := next[id]
		switch {
		case !ok:
			differences = append(differences, fmt.Errorf("released policy code %s no longer resolves in persisted receipts", id))
		case prior.retired && !got.retired:
			differences = append(differences, fmt.Errorf("retired policy code %s became live", id))
		case !got.retired && prior.approval != got.approval:
			differences = append(differences, fmt.Errorf("released policy code %s changed approval identity", id))
		// Early approval catalogs had no declared UI visibility.
		case prior.visibility != "" && got.visibility != prior.visibility:
			differences = append(differences, fmt.Errorf("released policy code %s changed visibility from %q to %q", id, prior.visibility, got.visibility))
		}
	}
	return errors.Join(differences...)
}

type receiptCode struct {
	visibility api.ToolResultUiVisibility
	retired    bool
	approval   bool
}

// Read each tree independently. The check must see the candidate's edits
// even if the checking binary was built with a different embedded catalog.
func receiptCodes(ctx context.Context, source releaseSource, live map[string]codeSignature, historical bool) (map[string]receiptCode, error) {
	paths, err := source.paths(packsRoot)
	if err != nil {
		return nil, err
	}
	read := func(rel config.Rel) ([]byte, error) {
		name := "lycaon/config/" + rel.String()
		if !slices.Contains(paths, name) {
			return nil, nil
		}
		body, err := source.show(name)
		if err == nil && len(body) == 0 {
			return nil, fmt.Errorf("empty receipt catalog %s", name)
		}
		return body, err
	}
	raw, err := read(config.PolicyVocabulary)
	if err != nil {
		return nil, err
	}
	if !historical && raw == nil && len(live) != 0 {
		return nil, fmt.Errorf("live policy codes require %s", config.PolicyVocabulary)
	}
	var vocabulary *policycode.Vocabulary
	if raw != nil {
		vocabulary, err = policycode.ParseVocabulary(raw)
		if err != nil {
			return nil, err
		}
	}
	codes := make(map[string]receiptCode, len(live))
	for id, row := range live {
		var visibility api.ToolResultUiVisibility
		if vocabulary == nil {
			visibility = preCatalogVisibility(row)
		} else {
			visibility, err = vocabulary.Visibility(row.metadata())
			if err != nil {
				return nil, fmt.Errorf("policy code %s: %w", id, err)
			}
		}
		codes[id] = receiptCode{visibility: visibility}
	}
	raw, err = read(config.ApprovalOutcomeCodes)
	if err != nil {
		return nil, err
	}
	var approvals approvaloutcome.Config
	if raw != nil {
		if historical {
			// Older scenarios had fields the current renderer no longer consumes.
			if err := yaml.Unmarshal(raw, &approvals); err != nil {
				return nil, err
			}
		} else {
			if err := config.DecodeYAML(raw, &approvals); err != nil {
				return nil, err
			}
			if err := approvaloutcome.ValidateRows(ctx, &approvals); err != nil {
				return nil, err
			}
		}
	}
	for id, outcome := range approvals.Outcomes {
		if _, ok := codes[id]; ok {
			return nil, fmt.Errorf("approval outcome %s duplicates a live policy code", id)
		}
		codes[id] = receiptCode{visibility: outcome.UIVisibility, approval: true}
	}
	raw, err = read(config.RetiredPolicyCodes)
	if err != nil || raw == nil {
		return codes, err
	}
	retired, err := policycode.ParseRetired(raw)
	if err != nil {
		return nil, err
	}
	for id, row := range retired {
		if _, ok := codes[id]; ok {
			return nil, fmt.Errorf("retired policy code %s is still live", id)
		}
		codes[id] = receiptCode{visibility: row.UIVisibility, retired: true}
	}
	return codes, nil
}

// Frozen semantics of internal/guidance/tool_result.go:uiVisibilityForEntry
// in v1.0.0 through v1.0.2, before the policy vocabulary shipped. In those
// builds worker dispatch took precedence even over informational severity.
func preCatalogVisibility(row codeSignature) api.ToolResultUiVisibility {
	norm := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	switch norm(row.Category) {
	case "worker_dispatch":
		return api.ToolResultUiVisibilityNormal
	case "informational", "advisory", "expected_behavior":
		return api.ToolResultUiVisibilityBenign
	}
	severity := norm(row.Severity)
	if severity == "info" || severity == "warning" || strings.HasPrefix(norm(row.Emit), "guard:") {
		return api.ToolResultUiVisibilityBenign
	}
	return api.ToolResultUiVisibilityNormal
}
