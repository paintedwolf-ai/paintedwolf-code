package recall

import (
	"strings"
	"time"
)

func scanViewSpecs() []ViewSpec {
	return []ViewSpec{
		{
			Name:        "scan.list",
			Operation:   "scan_list",
			Description: "List recent code scans for the active host-bound project root.",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     100,
						"description": "Maximum scans to return (default 20, max 100).",
					},
				},
				"additionalProperties": false,
			},
			CanonicalExample: map[string]any{"limit": 20},
			Validate:         validateScanListParams,
		},
		{
			Name:        "scan.summary",
			Operation:   "scan_summary",
			Description: "Read status, counts, and guidance for one scan, an exact scan_pack id list, or a full pass_id.",
			Modes:       []string{"summary", "full"},
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scan_ids": map[string]any{
						"type":        "array",
						"minItems":    1,
						"uniqueItems": true,
						"items":       map[string]any{"type": "string", "minLength": 1},
					},
					"pass_id": map[string]any{"type": "string", "minLength": 1},
					"view":    map[string]any{"type": "string", "enum": []any{"summary", "full"}},
				},
				"additionalProperties": false,
			},
			CanonicalExample: map[string]any{"scan_ids": []any{"<scan-id>"}, "view": "summary"},
			Validate:         validateScanSummaryParams,
		},
		{
			Name:        "scan.findings",
			Operation:   "scan_query",
			Description: "Page scan findings, rule/advisory groups, coverage diagnostics, or workflow inventory accounting.",
			Modes:       []string{"findings", "groups", "coverage", "accounting"},
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scan_ids": map[string]any{
						"type":        "array",
						"minItems":    1,
						"uniqueItems": true,
						"items":       map[string]any{"type": "string", "minLength": 1},
					},
					"selector": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []any{"scanner", "paths"},
						"properties": map[string]any{
							"scanner": map[string]any{"type": "string", "minLength": 1},
							"paths": map[string]any{
								"type":     "array",
								"minItems": 1,
								"items":    map[string]any{"type": "string", "minLength": 1},
							},
						},
					},
					"inventory_revision": map[string]any{"type": "string"},
					"rule_id":            map[string]any{"type": "string"},
					"path":               map[string]any{"type": "string"},
					"code":               map[string]any{"type": "string"},
					"level":              map[string]any{"type": "string", "enum": []any{"critical", "high", "medium", "low", "info", "unknown"}},
					"cursor":             map[string]any{"type": "string", "minLength": 1},
					"offset":             map[string]any{"type": "integer", "minimum": 0},
					"kind":               map[string]any{"type": "string"},
					"advisory_id":        map[string]any{"type": "string"},
					"fingerprint":        map[string]any{"type": "string"},
					"view":               map[string]any{"type": "string", "enum": []any{"findings", "groups", "coverage", "accounting"}},
					"warning_kind":       map[string]any{"type": "string"},
					"construct":          map[string]any{"type": "string"},
					"limit":              map[string]any{"type": "integer", "minimum": 1},
					"dedupe":             map[string]any{"type": "boolean"},
					"introduced_since":   map[string]any{"type": "string"},
					"fixed_since":        map[string]any{"type": "string"},
				},
				"required":             []any{"scan_ids"},
				"additionalProperties": false,
			},
			CanonicalExample: map[string]any{"scan_ids": []any{"<scan-id>"}, "view": "findings"},
			Validate:         validateScanFindingsParams,
		},
		{
			Name:        "scan.compare",
			Operation:   "scan_compare",
			Description: "Compare a completed scan against an explicit or host-resolved preceding comparable baseline scan.",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"old_scan_id": map[string]any{"type": "string", "minLength": 1},
					"new_scan_id": map[string]any{"type": "string", "minLength": 1},
				},
				"required":             []any{"new_scan_id"},
				"additionalProperties": false,
			},
			CanonicalExample: map[string]any{"new_scan_id": "<scan-id>"},
			Validate:         validateScanCompareParams,
		},
	}
}

func validateScanListParams(params map[string]any) error {
	if raw, exists := params["limit"]; exists {
		v, ok := int64FromAny(raw)
		if !ok || v < 1 || v > 100 {
			return &ErrRecordInvalid{Field: "record.params.limit", View: "scan.list", Reason: "limit must be an integer between 1 and 100"}
		}
	}
	return nil
}

func validateScanSummaryParams(params map[string]any) error {
	passID, _ := params["pass_id"].(string)
	passID = strings.TrimSpace(passID)
	hasScanIDs := hasNonEmptyStringSlice(params["scan_ids"])
	if passID != "" && hasScanIDs {
		return &ErrRecordInvalid{Field: "record.params", View: "scan.summary", Reason: "scan_ids and pass_id are mutually exclusive"}
	}
	if passID == "" && !hasScanIDs {
		return &ErrRecordInvalid{Field: "record.params", View: "scan.summary", Reason: "scan_ids or pass_id is required"}
	}
	return nil
}

func validateScanFindingsParams(params map[string]any) error {
	if !hasNonEmptyStringSlice(params["scan_ids"]) {
		return &ErrRecordInvalid{Field: "record.params.scan_ids", View: "scan.findings", Reason: "scan_ids must contain at least one non-empty scan id"}
	}
	if raw, exists := params["offset"]; exists {
		if v, ok := int64FromAny(raw); !ok || v < 0 {
			return &ErrRecordInvalid{Field: "record.params.offset", View: "scan.findings", Reason: "offset must be a non-negative int64 integer"}
		}
	}
	if raw, exists := params["limit"]; exists {
		if v, ok := int64FromAny(raw); !ok || v < 1 {
			return &ErrRecordInvalid{Field: "record.params.limit", View: "scan.findings", Reason: "limit must be a positive int64 integer"}
		}
	}
	for _, field := range []string{"introduced_since", "fixed_since"} {
		if raw, exists := params[field]; exists {
			text, _ := raw.(string)
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			if _, err := time.Parse(time.RFC3339, text); err != nil {
				return &ErrRecordInvalid{Field: "record.params." + field, View: "scan.findings", Reason: field + " must be an RFC 3339 time"}
			}
		}
	}
	return nil
}

func validateScanCompareParams(params map[string]any) error {
	newID, _ := params["new_scan_id"].(string)
	if strings.TrimSpace(newID) == "" {
		return &ErrRecordInvalid{Field: "record.params.new_scan_id", View: "scan.compare", Reason: "new_scan_id is required"}
	}
	return nil
}

func hasNonEmptyStringSlice(v any) bool {
	switch items := v.(type) {
	case []string:
		for _, s := range items {
			if strings.TrimSpace(s) != "" {
				return true
			}
		}
	case []any:
		for _, item := range items {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				return true
			}
		}
	}
	return false
}
