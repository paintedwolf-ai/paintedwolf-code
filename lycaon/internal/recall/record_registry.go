package recall

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// RecordViewHelp is the built-in side-effect-free discovery view.
const RecordViewHelp = "help"

// RecordRequest selects one typed record view and its parameters.
type RecordRequest struct {
	View   string         `json:"view"`
	Params map[string]any `json:"params,omitempty"`
}

// RecordContinuation is a canonical recall call for a record view.
type RecordContinuation struct {
	Record RecordRequest `json:"record"`
}

// RecordResult carries a dispatched record view response or help payload.
// Views with multiple independent cursors (such as worker.history before and
// before_round) also populate NextRequests keyed by cursor dimension.
type RecordResult struct {
	View         string                         `json:"view"`
	Status       string                         `json:"status,omitempty"`
	Data         any                            `json:"data,omitempty"`
	NextRequest  *RecordContinuation            `json:"next_request,omitempty"`
	NextRequests map[string]*RecordContinuation `json:"next_requests,omitempty"`
}

// RecordAuthorizer decides whether caller may discover or invoke a record view.
type RecordAuthorizer func(ctx context.Context, caller Caller, view string) bool

// ViewHandler executes a validated and authorized record view request.
type ViewHandler func(ctx context.Context, caller Caller, params map[string]any) (*RecordResult, error)

// RecordOperationGate enforces operation-specific host admission (such as
// workflow gates, approval, or resource controls) before dispatching a view.
type RecordOperationGate func(ctx context.Context, caller Caller, view, operation string, params map[string]any) error

// ViewSpec declaratively defines one recall record view: its mapped host
// operation, closed parameter schema, optional semantic validation, help
// metadata, and execution handler.
type ViewSpec struct {
	Name             string
	Operation        string
	Description      string
	Modes            []string
	ParamsSchema     map[string]any
	CanonicalExample map[string]any
	Validate         func(params map[string]any) error
	Handler          ViewHandler
}

// HelpViewSummary summarizes one authorized view in {"record":{"view":"help"}}.
type HelpViewSummary struct {
	View        string   `json:"view"`
	Description string   `json:"description"`
	Modes       []string `json:"modes,omitempty"`
}

// HelpViewDetail describes one authorized view in {"record":{"view":"help","params":{"view":"..."}}}.
type HelpViewDetail struct {
	View          string              `json:"view"`
	Description   string              `json:"description"`
	Modes         []string            `json:"modes,omitempty"`
	Schema        map[string]any      `json:"schema"`
	CanonicalCall *RecordContinuation `json:"canonical_call"`
}

type registeredView struct {
	spec        ViewSpec
	schemaBytes []byte
}

// RecordRegistry holds declarative typed record view definitions and powers
// listing, side-effect-free help, canonical next requests, and validated dispatch.
type RecordRegistry struct {
	mu    sync.RWMutex
	views map[string]registeredView
	order []string
}

var helpParamsSchemaBytes = mustMarshalSchema(map[string]any{
	"type": "object",
	"properties": map[string]any{
		"view": map[string]any{
			"type":        "string",
			"minLength":   1,
			"description": "Authorized view name to inspect.",
		},
	},
	"additionalProperties": false,
})

// NewRecordRegistry creates an empty record view registry.
func NewRecordRegistry() *RecordRegistry {
	return &RecordRegistry{views: make(map[string]registeredView)}
}

// NewStockRecordRegistry builds a registry pre-populated with the five CT09
// stock record view specifications compiled from their reader schemas.
func NewStockRecordRegistry() *RecordRegistry {
	reg := NewRecordRegistry()
	for _, spec := range stockViewSpecs() {
		if err := reg.Register(spec); err != nil {
			panic(fmt.Sprintf("recall: invalid stock view spec %q: %v", spec.Name, err))
		}
	}
	return reg
}

// Register adds a declarative view spec with a closed JSON Schema validator.
func (r *RecordRegistry) Register(spec ViewSpec) error {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return fmt.Errorf("recall record registry: view name is required")
	}
	if name == RecordViewHelp {
		return fmt.Errorf("recall record registry: %q is reserved", RecordViewHelp)
	}
	if spec.ParamsSchema == nil {
		return fmt.Errorf("recall record registry: view %q requires a closed ParamsSchema", name)
	}
	if typ, _ := spec.ParamsSchema["type"].(string); typ != "object" {
		return fmt.Errorf("recall record registry: view %q ParamsSchema must have type=object", name)
	}
	if addl, ok := spec.ParamsSchema["additionalProperties"].(bool); !ok || addl {
		return fmt.Errorf("recall record registry: view %q ParamsSchema must set additionalProperties=false", name)
	}
	schemaBytes, err := json.Marshal(spec.ParamsSchema)
	if err != nil {
		return fmt.Errorf("recall record registry: marshal schema for %q: %w", name, err)
	}
	// Verify schema compiles at registration time.
	if err := toolcontract.ValidateArgumentInstance(schemaBytes, []byte(`{}`)); err != nil {
		// An empty object may fail required-property validation, which is expected;
		// only schema compilation errors are fatal here. Re-check by compiling via
		// a dummy check only if not a jsonschema validation error.
		if !isSchemaValidationError(err) {
			return fmt.Errorf("recall record registry: compile schema for %q: %w", name, err)
		}
	}

	spec.Name = name
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.views[name]; exists {
		return fmt.Errorf("recall record registry: duplicate view %q", name)
	}
	r.views[name] = registeredView{spec: spec, schemaBytes: schemaBytes}
	r.order = append(r.order, name)
	slices.Sort(r.order)
	return nil
}

// BindHandler attaches or replaces the execution handler for a registered view
// by replacing its registry entry immutably.
func (r *RecordRegistry) BindHandler(view string, handler ViewHandler) error {
	key := strings.TrimSpace(view)
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.views[key]
	if !ok {
		return fmt.Errorf("recall record registry: unknown view %q", view)
	}
	updated := entry
	updated.spec.Handler = handler
	r.views[key] = updated
	return nil
}

// OperationForView returns the underlying host operation mapped to view.
func (r *RecordRegistry) OperationForView(view string) (string, bool) {
	r.mu.RLock()
	entry, ok := r.views[strings.TrimSpace(view)]
	r.mu.RUnlock()
	if !ok || strings.TrimSpace(entry.spec.Operation) == "" {
		return "", false
	}
	return entry.spec.Operation, true
}

// ViewForOperation returns the registered record view mapped from operation.
func (r *RecordRegistry) ViewForOperation(operation string) (string, bool) {
	target := strings.TrimSpace(operation)
	if target == "" {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, name := range r.order {
		if r.views[name].spec.Operation == target {
			return name, true
		}
	}
	return "", false
}

// RegisteredViewOperations returns a snapshot map of view name -> host operation.
func (r *RecordRegistry) RegisteredViewOperations() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]string, len(r.order))
	for _, name := range r.order {
		out[name] = r.views[name].spec.Operation
	}
	return out
}

// ValidateRequest validates a record request against the closed host schema
// and semantic validator for the selected view without dispatching.
func (r *RecordRegistry) ValidateRequest(req RecordRequest) error {
	view := strings.TrimSpace(req.View)
	if view == "" {
		return &ErrRecordInvalid{Field: "record.view", Reason: "view is required"}
	}
	recMap := map[string]any{"view": view}
	if req.Params != nil {
		recMap["params"] = req.Params
	}
	if err := checkRecordBounds(recMap, view); err != nil {
		return err
	}
	if view == RecordViewHelp {
		return validateParamsAgainstSchema(RecordViewHelp, helpParamsSchemaBytes, req.Params)
	}
	r.mu.RLock()
	entry, ok := r.views[view]
	r.mu.RUnlock()
	if !ok {
		return &ErrRecordInvalid{Field: "record.view", View: view, Reason: fmt.Sprintf("unknown record view %q", view)}
	}
	return validateViewParams(&entry, req.Params)
}

// CanonicalNextRequest constructs a canonical recall record continuation and
// verifies it passes the view's closed host validator.
func (r *RecordRegistry) CanonicalNextRequest(view string, params map[string]any) (*RecordContinuation, error) {
	req := RecordRequest{View: strings.TrimSpace(view), Params: params}
	if err := r.ValidateRequest(req); err != nil {
		return nil, err
	}
	return &RecordContinuation{Record: req}, nil
}

// Dispatch validates authorization and closed parameter schemas before invoking
// the registered view handler. Help requests are always side-effect-free.
func (r *RecordRegistry) Dispatch(ctx context.Context, caller Caller, auth RecordAuthorizer, req RecordRequest) (*RecordResult, error) {
	return r.DispatchWithGate(ctx, caller, auth, nil, req)
}

// DispatchWithGate validates authorization, operation-specific admission gates,
// and closed parameter schemas before invoking the registered view handler.
func (r *RecordRegistry) DispatchWithGate(ctx context.Context, caller Caller, auth RecordAuthorizer, gate RecordOperationGate, req RecordRequest) (*RecordResult, error) {
	return r.DispatchWithVisibilityAndGate(ctx, caller, auth, nil, gate, req)
}

// DispatchWithVisibilityAndGate uses auth and optional side-effect-free
// visibility for help discovery/detail, while consulting auth and gate (which
// fails closed when nil) for direct execution.
func (r *RecordRegistry) DispatchWithVisibilityAndGate(ctx context.Context, caller Caller, auth RecordAuthorizer, visibility RecordAuthorizer, gate RecordOperationGate, req RecordRequest) (*RecordResult, error) {
	view := strings.TrimSpace(req.View)
	if view == "" {
		return nil, &ErrRecordInvalid{Field: "record.view", Reason: "view is required"}
	}
	recMap := map[string]any{"view": view}
	if req.Params != nil {
		recMap["params"] = req.Params
	}
	if err := checkRecordBounds(recMap, view); err != nil {
		return nil, err
	}
	if view == RecordViewHelp {
		return r.dispatchHelp(ctx, caller, auth, visibility, req.Params)
	}

	r.mu.RLock()
	entry, ok := r.views[view]
	r.mu.RUnlock()
	if !ok {
		return nil, &ErrRecordInvalid{Field: "record.view", View: view, Reason: fmt.Sprintf("unknown record view %q", view)}
	}
	if auth == nil || !auth(ctx, caller, view) {
		return nil, &ErrRecordDenied{View: view, Reason: "view is not authorized for this caller"}
	}
	if err := validateViewParams(&entry, req.Params); err != nil {
		return nil, err
	}
	params := req.Params
	if params == nil {
		params = map[string]any{}
	}
	if gate == nil {
		return nil, &ErrRecordDenied{View: view, Reason: "operation admission gate is not configured"}
	}
	if err := gate(ctx, caller, view, entry.spec.Operation, params); err != nil {
		return nil, err
	}
	handler := entry.spec.Handler
	if handler == nil {
		return nil, &ErrRecordUnavailable{View: view, Reason: "view handler is not bound"}
	}
	return handler(ctx, caller, params)
}

func (r *RecordRegistry) dispatchHelp(ctx context.Context, caller Caller, auth RecordAuthorizer, visibility RecordAuthorizer, params map[string]any) (*RecordResult, error) {
	if err := validateParamsAgainstSchema(RecordViewHelp, helpParamsSchemaBytes, params); err != nil {
		return nil, err
	}
	targetView, _ := params["view"].(string)
	targetView = strings.TrimSpace(targetView)

	visible := func(name string) bool {
		if auth == nil || !auth(ctx, caller, name) {
			return false
		}
		if visibility != nil && !visibility(ctx, caller, name) {
			return false
		}
		return true
	}

	if targetView == "" {
		// Fail closed when no authorizer is configured.
		if auth == nil {
			return &RecordResult{
				View:   RecordViewHelp,
				Status: "ok",
				Data:   map[string]any{"views": []HelpViewSummary{}},
			}, nil
		}
		// Snapshot view specs before releasing RLock so external auth callbacks never run under lock.
		r.mu.RLock()
		specs := make([]ViewSpec, 0, len(r.order))
		for _, name := range r.order {
			specs = append(specs, r.views[name].spec)
		}
		r.mu.RUnlock()

		summaries := make([]HelpViewSummary, 0, len(specs))
		for _, spec := range specs {
			if !visible(spec.Name) {
				continue
			}
			summaries = append(summaries, HelpViewSummary{
				View:        spec.Name,
				Description: spec.Description,
				Modes:       slices.Clone(spec.Modes),
			})
		}
		return &RecordResult{
			View:   RecordViewHelp,
			Status: "ok",
			Data:   map[string]any{"views": summaries},
		}, nil
	}

	r.mu.RLock()
	entry, ok := r.views[targetView]
	var spec ViewSpec
	if ok {
		spec = entry.spec
	}
	r.mu.RUnlock()

	if !ok {
		return nil, &ErrRecordInvalid{Field: "record.params.view", View: RecordViewHelp, Reason: fmt.Sprintf("unknown record view %q", targetView)}
	}
	if !visible(targetView) {
		return nil, &ErrRecordDenied{View: targetView, Reason: "view is not authorized for this caller"}
	}
	canonical := &RecordContinuation{
		Record: RecordRequest{View: spec.Name, Params: spec.CanonicalExample},
	}
	return &RecordResult{
		View:   RecordViewHelp,
		Status: "ok",
		Data: HelpViewDetail{
			View:          spec.Name,
			Description:   spec.Description,
			Modes:         slices.Clone(spec.Modes),
			Schema:        spec.ParamsSchema,
			CanonicalCall: canonical,
		},
	}, nil
}

func validateViewParams(entry *registeredView, params map[string]any) error {
	if err := validateParamsAgainstSchema(entry.spec.Name, entry.schemaBytes, params); err != nil {
		return err
	}
	if entry.spec.Validate != nil {
		effective := params
		if effective == nil {
			effective = map[string]any{}
		}
		if err := entry.spec.Validate(effective); err != nil {
			return err
		}
	}
	return nil
}

func validateParamsAgainstSchema(view string, schemaBytes []byte, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	encoded, err := json.Marshal(params)
	if err != nil {
		return &ErrRecordInvalid{Field: "record.params", View: view, Reason: fmt.Sprintf("encode params: %v", err)}
	}
	if err := toolcontract.ValidateArgumentInstance(schemaBytes, encoded); err != nil {
		return &ErrRecordInvalid{Field: "record.params", View: view, Reason: err.Error()}
	}
	return nil
}

func isSchemaValidationError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "jsonschema validation failed")
}

func mustMarshalSchema(schema map[string]any) []byte {
	b, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	return b
}

func stockViewSpecs() []ViewSpec {
	return []ViewSpec{
		{
			Name:        "held.call",
			Operation:   "held_result",
			Description: "Read a held call by its exact handle in this session (running, stopped, or settled).",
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
			CanonicalExample: map[string]any{"handle": "<held-handle>"},
		},
		{
			Name:        "source.history",
			Operation:   "source_history",
			Description: "Query the source ledger for file effects, line attribution, session paths, historical version content, diffs, or session overview.",
			Modes:       []string{"effects", "lines", "mine", "version", "diff", "overview"},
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
			CanonicalExample: map[string]any{"mode": "overview"},
			Validate:         validateSourceHistoryParams,
		},
		{
			Name:        "worker.history",
			Operation:   "worker_history",
			Description: "Read one worker's rounds, result handles, and messages newest first.",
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
			CanonicalExample: map[string]any{"worker": "<worker-name>"},
			Validate:         validateWorkerHistoryParams,
		},
		{
			Name:        "shared.findings",
			Operation:   "read_findings",
			Description: "Read one shared finding's retained body by finding_id, or page ordered finding summaries via findings_after.",
			ParamsSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"finding_id":     map[string]any{"type": "integer", "minimum": 1},
					"findings_after": map[string]any{"type": "integer", "minimum": 0},
				},
				"additionalProperties": false,
			},
			CanonicalExample: map[string]any{"findings_after": 0},
			Validate:         validateSharedFindingsParams,
		},
		{
			Name:        "workflow.review",
			Operation:   "read_review",
			Description: "Read workflow review summary, sealed assignments, or a reviewer's assigned subject page.",
			Modes:       []string{"summary", "assignments", "subject"},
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
			CanonicalExample: map[string]any{"view": "summary"},
			Validate:         validateWorkflowReviewParams,
		},
		{
			Name:        "job.output",
			Operation:   "command_output",
			Description: "Read command job output since cursor and current host-observed network facts.",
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
			CanonicalExample: map[string]any{"handle": "<job-handle>", "cursor": 0},
			Validate:         validateJobOutputParams,
		},
		{
			Name:        "terminal.output",
			Operation:   "terminal_read",
			Description: "Read incremental PTY output since the last read (idle/timeout bounded).",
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
			CanonicalExample: map[string]any{"id": "<terminal-id>"},
			Validate:         validateTerminalOutputParams,
		},
	}
}

func validateSourceHistoryParams(params map[string]any) error {
	mode, _ := params["mode"].(string)
	path, _ := params["path"].(string)
	versionID, _ := params["version_id"].(string)
	baseVersionID, _ := params["base_version_id"].(string)

	if mode == "" {
		if path != "" {
			mode = "effects"
		} else {
			mode = "overview"
		}
	}
	if baseVersionID != "" && versionID == "" {
		return &ErrRecordInvalid{Field: "record.params.base_version_id", View: "source.history", Reason: "base_version_id requires version_id"}
	}
	if mode == "version" && versionID == "" {
		return &ErrRecordInvalid{Field: "record.params.version_id", View: "source.history", Reason: "version mode requires version_id"}
	}
	if mode != "mine" && mode != "overview" && path == "" {
		return &ErrRecordInvalid{Field: "record.params.path", View: "source.history", Reason: fmt.Sprintf("%s mode requires path", mode)}
	}
	startLine, hasStart := int64FromAny(params["start_line"])
	endLine, hasEnd := int64FromAny(params["end_line"])
	if hasStart && hasEnd && endLine < startLine {
		return &ErrRecordInvalid{Field: "record.params.end_line", View: "source.history", Reason: "end_line must be >= start_line"}
	}
	for _, field := range []string{"offset", "limit", "start_line", "end_line", "before_ordinal"} {
		if raw, exists := params[field]; exists {
			if _, ok := int64FromAny(raw); !ok {
				return &ErrRecordInvalid{Field: "record.params." + field, View: "source.history", Reason: field + " must be an exact int64 integer"}
			}
		}
	}
	return nil
}

func validateSharedFindingsParams(params map[string]any) error {
	rawID, hasID := params["finding_id"]
	rawAfter, hasAfter := params["findings_after"]
	if hasID && hasAfter {
		return &ErrRecordInvalid{Field: "record.params", View: "shared.findings", Reason: "finding_id and findings_after are mutually exclusive"}
	}
	if !hasID && !hasAfter {
		return &ErrRecordInvalid{Field: "record.params", View: "shared.findings", Reason: "either finding_id or findings_after is required"}
	}
	if hasID {
		if id, ok := int64FromAny(rawID); !ok || id < 1 {
			return &ErrRecordInvalid{Field: "record.params.finding_id", View: "shared.findings", Reason: "finding_id must be a positive int64 integer"}
		}
	}
	if hasAfter {
		if after, ok := int64FromAny(rawAfter); !ok || after < 0 {
			return &ErrRecordInvalid{Field: "record.params.findings_after", View: "shared.findings", Reason: "findings_after must be a non-negative int64 integer"}
		}
	}
	return nil
}

func validateWorkerHistoryParams(params map[string]any) error {
	for _, field := range []string{"before", "before_round", "limit"} {
		if raw, exists := params[field]; exists {
			if v, ok := int64FromAny(raw); !ok || v < 1 {
				return &ErrRecordInvalid{Field: "record.params." + field, View: "worker.history", Reason: field + " must be a positive int64 integer"}
			}
		}
	}
	return nil
}

func validateWorkflowReviewParams(params map[string]any) error {
	subview, _ := params["view"].(string)
	assignmentID, _ := params["assignment_id"].(string)
	if subview == "subject" && strings.TrimSpace(assignmentID) == "" {
		return &ErrRecordInvalid{Field: "record.params.assignment_id", View: "workflow.review", Reason: "subject view requires assignment_id"}
	}
	return nil
}

func validateJobOutputParams(params map[string]any) error {
	handle, _ := params["handle"].(string)
	if strings.TrimSpace(handle) == "" {
		return &ErrRecordInvalid{Field: "record.params.handle", View: "job.output", Reason: "handle is required"}
	}
	rawCursor, exists := params["cursor"]
	if !exists {
		return &ErrRecordInvalid{Field: "record.params.cursor", View: "job.output", Reason: "cursor is required"}
	}
	switch v := rawCursor.(type) {
	case string:
		if !isCanonicalDecimalString(v) {
			return &ErrRecordInvalid{Field: "record.params.cursor", View: "job.output", Reason: "cursor must be a non-negative integer or canonical decimal string"}
		}
		if _, err := parseNonNegInt64Decimal(v); err != nil {
			return &ErrRecordInvalid{Field: "record.params.cursor", View: "job.output", Reason: "cursor exceeds int64 range"}
		}
	default:
		n, ok := int64FromAny(rawCursor)
		if !ok || n < 0 {
			return &ErrRecordInvalid{Field: "record.params.cursor", View: "job.output", Reason: "cursor must be a non-negative integer or canonical decimal string"}
		}
	}
	return nil
}

func validateTerminalOutputParams(params map[string]any) error {
	id, _ := params["id"].(string)
	if strings.TrimSpace(id) == "" {
		return &ErrRecordInvalid{Field: "record.params.id", View: "terminal.output", Reason: "id is required"}
	}
	for _, field := range []string{"idle_ms", "timeout_ms"} {
		if raw, exists := params[field]; exists {
			if n, ok := int64FromAny(raw); !ok || n < 1 {
				return &ErrRecordInvalid{Field: "record.params." + field, View: "terminal.output", Reason: field + " must be a positive integer"}
			}
		}
	}
	if raw, exists := params["max_bytes"]; exists {
		if n, ok := int64FromAny(raw); !ok || n < 1024 || n > 65536 {
			return &ErrRecordInvalid{Field: "record.params.max_bytes", View: "terminal.output", Reason: "max_bytes must be between 1024 and 65536"}
		}
	}
	return nil
}

func isCanonicalDecimalString(s string) bool {
	if s == "" || len(s) > 19 {
		return false
	}
	if s == "0" {
		return true
	}
	if s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseNonNegInt64Decimal(s string) (int64, error) {
	var n int64
	for i := 0; i < len(s); i++ {
		d := int64(s[i] - '0')
		if n > (1<<63-1-d)/10 {
			return 0, fmt.Errorf("overflow")
		}
		n = n*10 + d
	}
	return n, nil
}

const maxSafeFloatInt = (1 << 53) - 1

func int64FromAny(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		if n >= -maxSafeFloatInt && n <= maxSafeFloatInt && float64(int64(n)) == n {
			return int64(n), true
		}
	}
	return 0, false
}
