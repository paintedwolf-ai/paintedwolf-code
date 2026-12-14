package recall

import (
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func scanViewSpecs() []ViewSpec {
	paramsFor := func(view string) map[string]any {
		c, ok := toolcontract.LookupBuiltinRecallViewContract(view)
		if !ok {
			panic("missing builtin recall view contract: " + view)
		}
		return c.ParamsSchema
	}
	return []ViewSpec{
		{
			Name:             "scan.list",
			Operation:        "scan_list",
			Description:      "List recent code scans for the active host-bound project root.",
			ParamsSchema:     paramsFor("scan.list"),
			CanonicalExample: map[string]any{"limit": 20},
			Validate:         validateScanListParams,
		},
		{
			Name:             "scan.summary",
			Operation:        "scan_summary",
			Description:      "Read status, counts, and guidance for one scan, an exact scan_pack id list, or a full pass_id.",
			Modes:            []string{"summary", "full"},
			ParamsSchema:     paramsFor("scan.summary"),
			CanonicalExample: map[string]any{"scan_ids": []any{"<scan-id>"}, "view": "summary"},
			Validate:         validateScanSummaryParams,
		},
		{
			Name:             "scan.findings",
			Operation:        "scan_query",
			Description:      "Page scan findings, rule/advisory groups, coverage diagnostics, or workflow inventory accounting.",
			Modes:            []string{"findings", "groups", "coverage", "accounting"},
			ParamsSchema:     paramsFor("scan.findings"),
			CanonicalExample: map[string]any{"scan_ids": []any{"<scan-id>"}, "view": "findings"},
			Validate:         validateScanFindingsParams,
		},
		{
			Name:             "scan.compare",
			Operation:        "scan_compare",
			Description:      "Compare a completed scan against an explicit or host-resolved preceding comparable baseline scan.",
			ParamsSchema:     paramsFor("scan.compare"),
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
