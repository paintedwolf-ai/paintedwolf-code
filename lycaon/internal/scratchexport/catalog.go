package scratchexport

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
)

// SaveAsArgName is the single optional tool property name for saving results to scratch.
const SaveAsArgName = "save_as"

// ProducerSpec declares the format, selector path, and default custody for one
// save_as-capable tool or recall record view.
type ProducerSpec struct {
	Name              string
	DefaultFormat     Format
	DedicatedSelector bool
	DefaultCustody    CustodyClass
}

// EligibleTools is the complete table of top-level tools that may project save_as.
var EligibleTools = map[string]ProducerSpec{
	"recall":            {Name: "recall", DefaultFormat: FormatJSON, DedicatedSelector: true, DefaultCustody: CustodyMixed},
	"fetch_url":         {Name: "fetch_url", DefaultFormat: FormatText, DedicatedSelector: true, DefaultCustody: CustodyExternal},
	"web_search":        {Name: "web_search", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyExternal},
	"terminal_snapshot": {Name: "terminal_snapshot", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyMixed},
	"page_snapshot":     {Name: "page_snapshot", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyExternal},
	"verify":            {Name: "verify", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyMixed},
}

// RecordViewSpecs declares producer semantics for recall.record views.
var RecordViewSpecs = map[string]ProducerSpec{
	"scan.findings":   {Name: "scan.findings", DefaultFormat: FormatJSONL, DedicatedSelector: true, DefaultCustody: CustodyLocal},
	"scan.list":       {Name: "scan.list", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"scan.summary":    {Name: "scan.summary", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"scan.compare":    {Name: "scan.compare", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"source.history":  {Name: "source.history", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"worker.history":  {Name: "worker.history", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"shared.findings": {Name: "shared.findings", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"workflow.review": {Name: "workflow.review", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"held.call":       {Name: "held.call", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"job.output":      {Name: "job.output", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
	"terminal.output": {Name: "terminal.output", DefaultFormat: FormatJSON, DedicatedSelector: false, DefaultCustody: CustodyLocal},
}

// ToolSupportsSaveAs reports whether toolName belongs to the save_as family.
func ToolSupportsSaveAs(toolName string) (ProducerSpec, bool) {
	spec, ok := EligibleTools[strings.TrimSpace(toolName)]
	return spec, ok
}

// RecordViewSpec returns the producer specification for a recall.record view.
func RecordViewSpec(view string) (ProducerSpec, bool) {
	spec, ok := RecordViewSpecs[strings.TrimSpace(view)]
	return spec, ok
}

// ProjectionEligibility captures the turn-level capabilities required before
// save_as may be projected onto an eligible tool's schema.
type ProjectionEligibility struct {
	// SessionScratchAccessible is true when the caller's session has an
	// accessible writable scratch folder.
	SessionScratchAccessible bool
	// HasReader is true when an effective command or Python reader is callable
	// or addressable on the turn so the agent can read the saved file.
	HasReader bool
	// CanWriteScratch is true when the current posture permits creating a new
	// file in session scratch (false in Ask or read-only postures).
	CanWriteScratch bool
}

// Allowed reports whether save_as may be offered on toolName under e.
func (e ProjectionEligibility) Allowed(toolName string) bool {
	if !e.SessionScratchAccessible || !e.HasReader || !e.CanWriteScratch {
		return false
	}
	_, ok := ToolSupportsSaveAs(toolName)
	return ok
}

// SaveAsPropertySchema returns a fresh copy of the canonical JSON Schema
// property definition for save_as.
func SaveAsPropertySchema() map[string]any {
	return map[string]any{
		"type":        "string",
		"minLength":   1,
		"description": "Optional relative path inside @scratch to save the full result without clobbering existing files.",
	}
}

// ProjectSchema returns a cloned tool ArgsSchema with save_as added iff
// elig.Allowed(toolName) is true, or stripped when ineligible. Non-eligible
// tools are returned untouched.
func ProjectSchema(toolName string, schema map[string]any, elig ProjectionEligibility) map[string]any {
	if schema == nil {
		return nil
	}
	if _, eligible := ToolSupportsSaveAs(toolName); !eligible {
		return schema
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return schema
	}
	want := elig.Allowed(toolName)
	_, has := props[SaveAsArgName]
	if want == has {
		return schema
	}
	cloned := maps.Clone(schema)
	clonedProps := maps.Clone(props)
	if want {
		clonedProps[SaveAsArgName] = SaveAsPropertySchema()
	} else {
		delete(clonedProps, SaveAsArgName)
	}
	cloned["properties"] = clonedProps
	return cloned
}

// ProjectDeferredSchemas applies ProjectSchema uniformly to deferred tool
// schemas so deferred tools get the exact same save_as projection on load.
func ProjectDeferredSchemas(schemas map[string]map[string]any, elig ProjectionEligibility) map[string]map[string]any {
	if len(schemas) == 0 {
		return schemas
	}
	out := make(map[string]map[string]any, len(schemas))
	for name, schema := range schemas {
		out[name] = ProjectSchema(name, schema, elig)
	}
	return out
}

// HasEffectiveReader reports whether any callable tool name in callableNames
// provides an effective command or Python reader for scratch files.
// Deferred tool names must NOT be passed here.
func HasEffectiveReader(callableNames []string) bool {
	return slices.Contains(callableNames, "command") || slices.Contains(callableNames, "python")
}

// SavedSummary is the compact model-facing saved metadata returned inline on
// successful save_as exports (with no data body inline).
type SavedSummary struct {
	Path              string `json:"path"`
	RelPath           string `json:"rel_path,omitempty"`
	PythonPath        string `json:"python_path,omitempty"`
	Format            Format `json:"format"`
	Bytes             int64  `json:"bytes"`
	Complete          bool   `json:"complete"`
	Lines             *int64 `json:"lines,omitempty"`
	Rows              *int64 `json:"rows,omitempty"`
	OriginalTotal     *int64 `json:"original_total,omitempty"`
	ProducerTruncated bool   `json:"producer_truncated,omitempty"`
	ExportTruncated   bool   `json:"export_truncated,omitempty"`
	Continuation      any    `json:"continuation,omitempty"`
}

// SummaryFromReceipt projects Receipt into the compact model-facing SavedSummary.
// Path fields carry pure literal path data (never executable shell syntax):
// Path is the virtual @scratch/<rel> address, RelPath is the literal relative
// path under $SCRATCH_DIR, and PythonPath is the literal /workspace/@scratch/<rel>
// mount path for Portable Python.
func SummaryFromReceipt(r Receipt) SavedSummary {
	rel := strings.TrimSpace(r.RelPath)
	if rel == "" && strings.HasPrefix(r.SavedPath, scratchVirtualPrefix) {
		rel = strings.TrimPrefix(r.SavedPath, scratchVirtualPrefix)
	}
	var pyPath string
	if rel != "" {
		pyPath = "/workspace/@scratch/" + rel
	}
	return SavedSummary{
		Path:              r.SavedPath,
		RelPath:           rel,
		PythonPath:        pyPath,
		Format:            r.Format,
		Bytes:             r.Bytes,
		Complete:          r.Complete,
		Lines:             cloneInt64Ptr(r.Lines),
		Rows:              cloneInt64Ptr(r.Rows),
		OriginalTotal:     cloneInt64Ptr(r.OriginalTotal),
		ProducerTruncated: r.ProducerTruncated,
		ExportTruncated:   r.ExportTruncated,
		Continuation:      r.Continuation,
	}
}

// FormatSavedEnvelope encodes a compact JSON receipt containing `saved` plus
// producer metadata fields (counts, status, warnings, continuation) and NO data
// body inline.
func FormatSavedEnvelope(receipt Receipt, metadata map[string]any) (string, error) {
	env := make(map[string]any, len(metadata)+1)
	for k, v := range metadata {
		if k == "saved" {
			continue
		}
		env[k] = v
	}
	env["saved"] = SummaryFromReceipt(receipt)
	raw, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// AttachExportFailure preserves the original completed operation result
// alongside a structured export_error when final publication fails after the
// operation already succeeded. It never encourages rerunning the completed
// operation, never leaks raw host paths from exportErr.Error(), and reports a
// safe diagnostic message plus an actionable export correction hint.
func AttachExportFailure(originalResult, dest string, exportErr error) string {
	safeDest := SafeScratchDestDisplay(dest)
	code := ErrorCode(exportErr)
	action, detail := safeExportFailureGuidance(exportErr)
	failure := map[string]any{
		"destination":         safeDest,
		"path":                safeDest,
		"code":                code,
		"operation_completed": true,
		"rerun_operation":     false,
		"export_action":       action,
		"detail":              detail,
	}
	trimmed := strings.TrimSpace(originalResult)
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
			obj["export_error"] = failure
			if raw, err := json.Marshal(obj); err == nil {
				return string(raw)
			}
		}
	}
	encoded, err := json.Marshal(map[string]any{
		"result":       originalResult,
		"export_error": failure,
	})
	if err != nil {
		return originalResult
	}
	return string(encoded)
}

// SafeScratchDestDisplay returns the normalized @scratch/<rel> destination when
// valid, or a static placeholder without reflecting invalid raw input or host paths.
func SafeScratchDestDisplay(raw string) string {
	if norm, err := NormalizeDestination(raw); err == nil && norm.DisplayPath != "" {
		return norm.DisplayPath
	}
	return "@scratch/<invalid>"
}

// SafeRejectDetail returns a static, provider-safe diagnostic message for a
// pre-execution save_as rejection without leaking raw host paths or err.Error().
func SafeRejectDetail(err error) string {
	switch {
	case errors.Is(err, ErrDestinationExists):
		return "destination already exists in @scratch; choose a new path before retrying"
	case errors.Is(err, ErrParentMissing):
		return "parent directory does not exist in @scratch; create it or choose an existing directory"
	case errors.Is(err, ErrParentNotDirectory):
		return "parent path in @scratch is not a directory"
	case errors.Is(err, ErrInvalidDestination), errors.Is(err, ErrReservedPath), errors.Is(err, ErrSymlinkComponent), errors.Is(err, ErrNonRegularTarget), errors.Is(err, ErrHardLinkTarget):
		return "save_as must name a new regular file at a valid relative path inside @scratch"
	case errors.Is(err, ErrWriteNotAuthorized):
		return "save_as is not authorized under the current session or turn posture"
	case errors.Is(err, ErrScratchUnavailable), errors.Is(err, ErrHostMetaUnavailable):
		return "session scratch is unavailable for save_as"
	case errors.Is(err, ErrQuotaExceeded):
		return "export exceeds available @scratch quota or spill ceiling"
	case errors.Is(err, ErrRecordTooLarge):
		return "single mandatory export record exceeds the effective byte ceiling"
	case errors.Is(err, ErrRecordedExportFailed):
		return "recorded scratch export for this invocation failed"
	default:
		return "scratch export request was rejected"
	}
}

func safeExportFailureGuidance(err error) (action, detail string) {
	switch {
	case errors.Is(err, ErrDestinationExists):
		return "choose_new_destination", "destination already exists in @scratch; existing file was preserved"
	case errors.Is(err, ErrParentMissing):
		return "create_parent_directory", "parent directory does not exist in @scratch"
	case errors.Is(err, ErrParentNotDirectory):
		return "choose_new_destination", "parent path in @scratch is not a directory"
	case errors.Is(err, ErrInvalidDestination), errors.Is(err, ErrReservedPath), errors.Is(err, ErrSymlinkComponent), errors.Is(err, ErrNonRegularTarget), errors.Is(err, ErrHardLinkTarget):
		return "use_valid_relative_path", "destination must be a new regular file at a valid relative path inside @scratch"
	case errors.Is(err, ErrQuotaExceeded):
		return "free_scratch_or_narrow_selection", "export exceeded available @scratch quota or configured spill ceiling"
	case errors.Is(err, ErrRecordTooLarge):
		return "narrow_selection_or_use_inline_result", "single mandatory export record exceeded the effective byte ceiling"
	case errors.Is(err, ErrWriteNotAuthorized):
		return "use_inline_result", "scratch export write is not authorized under current session posture"
	case errors.Is(err, ErrScratchUnavailable), errors.Is(err, ErrHostMetaUnavailable):
		return "use_inline_result", "session scratch export storage is unavailable"
	default:
		return "use_inline_result", "scratch export publication failed; original operation result was preserved"
	}
}

// AttachPendingExportFailure attaches a safe export_error to a still-running or
// parked operation response when durable pending-export ownership could not be
// persisted before relinquishing control. Unlike AttachExportFailure, it sets
// operation_completed=false so callers do not confuse a running operation with
// a completed one or promise pending export settlement.
func AttachPendingExportFailure(raw, rawDest string, exportErr error) string {
	action, detail := safeExportFailureGuidance(exportErr)
	errObj := map[string]any{
		"code":                ErrorCode(exportErr),
		"operation_completed": false,
		"rerun_operation":     false,
		"export_action":       action,
		"detail":              detail,
	}
	if disp := SafeScratchDestDisplay(rawDest); disp != "" {
		errObj["destination"] = disp
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err == nil && obj != nil {
		obj["export_error"] = errObj
		if encoded, mErr := json.Marshal(obj); mErr == nil {
			return string(encoded)
		}
	}
	encoded, err := json.Marshal(map[string]any{
		"result":       raw,
		"export_error": errObj,
	})
	if err != nil {
		return raw
	}
	return string(encoded)
}
