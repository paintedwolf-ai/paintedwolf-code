package toolcontract

import "strings"

// RecallViewContract declares the closed parameter schema for a stock recall record view.
type RecallViewContract struct {
	Name         string
	Operation    string
	ParamsSchema map[string]any
}

// BuiltinRecallViewContracts returns the declared stock recall record view contracts.
func BuiltinRecallViewContracts() []RecallViewContract {
	return []RecallViewContract{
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
