package scratchexport

import (
	"encoding/json"
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// SaveAsArgName is the single optional tool property name for saving results to scratch.
const SaveAsArgName = toolschema.SaveAsArgument

// producers is the set of save_as producers the bundled tool catalog declares.
// A bundled catalog that does not load offers no save_as; it fails boot elsewhere.
var producers = sync.OnceValue(func() map[string]bool {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		return nil
	}
	if _, err := toolschema.SaveAsProperty(); err != nil {
		return nil
	}
	out := map[string]bool{}
	for name, entry := range schemas.Tools {
		if entry.SaveAs {
			out[name] = true
		}
	}
	return out
})

// ToolSupportsSaveAs reports whether the tool catalog declares toolName a
// save_as producer.
func ToolSupportsSaveAs(toolName string) bool {
	return producers()[strings.TrimSpace(toolName)]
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
	return ToolSupportsSaveAs(toolName)
}

// ProjectSchema returns a cloned tool ArgsSchema with save_as added iff
// elig.Allowed(toolName) is true, or stripped when ineligible. Non-eligible
// tools are returned untouched.
func ProjectSchema(toolName string, schema map[string]any, elig ProjectionEligibility) map[string]any {
	if schema == nil {
		return nil
	}
	if !ToolSupportsSaveAs(toolName) {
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
	property, err := toolschema.SaveAsProperty()
	if err != nil {
		return schema
	}
	cloned := maps.Clone(schema)
	clonedProps := maps.Clone(props)
	if want {
		clonedProps[SaveAsArgName] = property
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

// HasEffectiveReader reports whether the frozen turn request admits an
// effective scratch file reader (Portable Python or a callable command with an
// admitted catalog file-reading operation). Deferred or restricted tools never
// satisfy this predicate.
func HasEffectiveReader(reach toolreach.Request) bool {
	return reach.CanReadScratchFile()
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
// Path is the virtual @scratch/<rel> address, RelPath the literal path under
// $SCRATCH_DIR, and PythonPath the Python expression that opens the same file.
func SummaryFromReceipt(r Receipt) SavedSummary {
	rel := strings.TrimSpace(r.RelPath)
	if rel == "" && strings.HasPrefix(r.SavedPath, scratchVirtualPrefix) {
		rel = strings.TrimPrefix(r.SavedPath, scratchVirtualPrefix)
	}
	var pyPath string
	if rel != "" {
		if python, ok := toolreach.PythonPath(scratchVirtualPrefix + rel); ok {
			pyPath = python.String()
		}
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
