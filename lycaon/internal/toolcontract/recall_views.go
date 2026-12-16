package toolcontract

import "strings"

// RecallViewContract declares the closed parameter schema for a stock recall record view.
type RecallViewContract struct {
	Name         string
	Operation    string
	ParamsSchema map[string]any
}

// RecallViewReachKey returns the reachability mark key for a recall record view.
func RecallViewReachKey(view string) string {
	return "recall_view:" + strings.TrimSpace(view)
}

// BuiltinRecallViewContracts returns the declared stock recall record view contracts.
func BuiltinRecallViewContracts() []RecallViewContract {
	return append([]RecallViewContract{
		{
			Name:      "held.call",
			Operation: "held_result",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"handle": map[string]any{"type": "string", "minLength": 1, "description": "Held call handle issued by this session."},
					"wait_ms": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"maximum":     30000,
						"description": "Optional bounded wait in milliseconds.",
					},
				},
				"required":             []any{"handle"},
				"additionalProperties": false,
			},
		},
		{
			Name:      "source.history",
			Operation: "source_history",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"mode":            map[string]any{"type": "string", "enum": []any{"effects", "lines", "mine", "version", "diff", "overview"}},
					"path":            map[string]any{"type": "string", "minLength": 1},
					"version_id":      map[string]any{"type": "string", "minLength": 1},
					"base_version_id": map[string]any{"type": "string", "minLength": 1},
					"offset":          map[string]any{"type": "integer", "minimum": 1},
					"limit":           map[string]any{"type": "integer", "minimum": 1, "maximum": 2000},
					"start_line":      map[string]any{"type": "integer", "minimum": 1},
					"end_line":        map[string]any{"type": "integer", "minimum": 1},
					"before_ordinal":  map[string]any{"type": "integer", "minimum": 1},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:      "worker.history",
			Operation: "worker_history",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"worker":       map[string]any{"type": "string", "minLength": 1},
					"before":       map[string]any{"type": "integer", "minimum": 1},
					"before_round": map[string]any{"type": "integer", "minimum": 1},
					"limit":        map[string]any{"type": "integer", "minimum": 1, "maximum": 63},
				},
				"required":             []any{"worker"},
				"additionalProperties": false,
			},
		},
		{
			Name:      "shared.findings",
			Operation: "read_findings",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"finding_id":     map[string]any{"type": "integer", "minimum": 1},
					"findings_after": map[string]any{"type": "integer", "minimum": 0},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:      "workflow.review",
			Operation: "read_review",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"view":          map[string]any{"type": "string", "enum": []any{"summary", "assignments", "subject"}},
					"assignment_id": map[string]any{"type": "string", "minLength": 1},
					"cursor":        map[string]any{"type": "string", "minLength": 1},
				},
				"required":             []any{"view"},
				"additionalProperties": false,
			},
		},
		{
			Name:      "job.output",
			Operation: "command_output",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"handle": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Live or recent command handle returned by command/verify.",
					},
					"cursor": map[string]any{
						"description": "Output offset: 0 initially, then exact next_cursor from the prior result.",
						"anyOf": []any{
							map[string]any{"type": "integer", "minimum": 0},
							map[string]any{"type": "string", "pattern": "^(0|[1-9][0-9]*)$", "maxLength": 19},
						},
					},
				},
				"required":             []any{"handle", "cursor"},
				"additionalProperties": false,
			},
		},
		{
			Name:      "terminal.output",
			Operation: "terminal_read",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Handle from terminal_open.",
					},
					"idle_ms": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Quiet window before returning (default host idle).",
					},
					"timeout_ms": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Hard per-call cap (default host timeout).",
					},
					"max_bytes": map[string]any{
						"type":        "integer",
						"minimum":     1024,
						"maximum":     65536,
						"description": "Maximum lossless output page size in bytes.",
					},
				},
				"required":             []any{"id"},
				"additionalProperties": false,
			},
		},
	}, builtinScanRecallViewContracts()...)
}

func builtinScanRecallViewContracts() []RecallViewContract {
	return []RecallViewContract{
		{
			Name:      "scan.list",
			Operation: "scan_list",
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
		},
		{
			Name:      "scan.summary",
			Operation: "scan_summary",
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
		},
		{
			Name:      "scan.findings",
			Operation: "scan_query",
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
		},
		{
			Name:      "scan.compare",
			Operation: "scan_compare",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"old_scan_id": map[string]any{"type": "string", "minLength": 1},
					"new_scan_id": map[string]any{"type": "string", "minLength": 1},
				},
				"required":             []any{"new_scan_id"},
				"additionalProperties": false,
			},
		},
	}
}

// LookupBuiltinRecallViewContract returns the closed parameter contract for view, if any.
func LookupBuiltinRecallViewContract(view string) (RecallViewContract, bool) {
	view = strings.TrimSpace(view)
	for _, c := range BuiltinRecallViewContracts() {
		if c.Name == view {
			return c, true
		}
	}
	return RecallViewContract{}, false
}
