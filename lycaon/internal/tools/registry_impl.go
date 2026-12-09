package tools

import (
	"github.com/lycaon/lycaon/internal/platform"

	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// DefaultRegistry is a thread-safe ToolRegistry backed by registered handlers.
// It also holds command operations: contracts command programs bind that have
// no model-callable handler and never appear among the tools.
type DefaultRegistry struct {
	mu          sync.RWMutex
	dynamicMu   sync.RWMutex
	definitions map[string]Definition
	operations  map[string]Definition
	catalog     map[string]ToolMeta
	// stageTools is the tool each natively dispatched program command is
	// admitted under; nil when no command program dispatches through here.
	stageTools map[string]string
}

// NewDefaultRegistry creates an empty registry.
func NewDefaultRegistry() *DefaultRegistry {
	return &DefaultRegistry{
		definitions: make(map[string]Definition),
		operations:  make(map[string]Definition),
	}
}

// NewCatalogRegistry creates a registry backed by the native metadata catalog.
func NewCatalogRegistry(catalog *toolschema.Config) (*DefaultRegistry, error) {
	if catalog == nil {
		return nil, fmt.Errorf("tool metadata catalog is required")
	}
	metadata := make(map[string]ToolMeta, len(catalog.Tools))
	for name := range catalog.Tools {
		declared, ok := catalog.ToolMeta(name)
		if !ok {
			continue
		}
		metadata[name] = cloneToolMeta(ToolMeta{
			Name:               declared.Name,
			Description:        declared.Description,
			DescriptionEffects: declared.DescriptionEffects,
			Tags:               declared.Tags,
			ArgsSchema:         declared.ArgsSchema,
		})
	}
	return &DefaultRegistry{
		definitions: make(map[string]Definition),
		operations:  make(map[string]Definition),
		catalog:     metadata,
	}, nil
}

// Register adds or replaces a tool handler.
func (r *DefaultRegistry) Register(name string, handler ToolHandler) error {
	contract, ok := toolcontract.Lookup(name)
	if !ok {
		return fmt.Errorf("tool %q has no invocation contract", name)
	}
	meta := ToolMeta{Name: name, Description: name + " tool", ArgsSchema: map[string]any{"type": "object"}}
	if r.catalog != nil {
		declared, found := r.catalog[name]
		if !found {
			return fmt.Errorf("tool %q has no metadata declaration", name)
		}
		meta = declared
	}
	return r.RegisterDefinition(Definition{
		Meta:     meta,
		Contract: contract, Handler: handler,
	})
}

// RegisterOperation publishes a command operation: its catalog metadata and
// contract, with no handler. Run, Definition and List never see it.
func (r *DefaultRegistry) RegisterOperation(name string) error {
	if !toolcontract.IsCommandOperation(name) {
		return fmt.Errorf("tool %q is not a command operation", name)
	}
	contract, ok := toolcontract.Lookup(name)
	if !ok {
		return fmt.Errorf("tool %q has no invocation contract", name)
	}
	meta := ToolMeta{Name: name, Description: name + " operation", ArgsSchema: map[string]any{"type": "object"}}
	if r.catalog != nil {
		declared, found := r.catalog[name]
		if !found {
			return fmt.Errorf("tool %q has no metadata declaration", name)
		}
		meta = declared
	}
	def, err := validateOperation(Definition{Meta: meta, Contract: contract})
	if err != nil {
		return err
	}
	def.Meta = cloneToolMeta(def.Meta)
	def.Contract = def.Contract.Clone()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, taken := r.definitions[name]; taken {
		return fmt.Errorf("tool %q is registered as a tool", name)
	}
	r.operations[name] = def
	return nil
}

// RegisterDerived publishes metadata computed by a runtime source.
func (r *DefaultRegistry) RegisterDerived(meta ToolMeta, handler ToolHandler) error {
	if r.catalog != nil {
		if _, declared := r.catalog[meta.Name]; declared {
			return fmt.Errorf("tool %q metadata is catalog-defined", meta.Name)
		}
	}
	contract, ok := toolcontract.Lookup(meta.Name)
	if !ok {
		return fmt.Errorf("tool %q has no invocation contract", meta.Name)
	}
	return r.RegisterDefinition(Definition{Meta: meta, Contract: contract, Handler: handler})
}

// RegisterDefinition publishes handler, metadata, and contract together.
func (r *DefaultRegistry) RegisterDefinition(def Definition) error {
	if r.catalog != nil && toolcontract.IsCommandOperation(def.Meta.Name) {
		return fmt.Errorf("operation %q runs through command and cannot register a callable handler", def.Meta.Name)
	}
	def, err := validateDefinition(def)
	if err != nil {
		return err
	}
	name := def.Meta.Name
	def.Meta = cloneToolMeta(def.Meta)
	def.Contract = def.Contract.Clone()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, taken := r.operations[name]; taken {
		return fmt.Errorf("tool %q is registered as a command operation", name)
	}
	r.definitions[name] = def
	return nil
}

func validateDefinition(def Definition) (Definition, error) {
	if def.Handler == nil {
		return Definition{}, fmt.Errorf("tool %q handler is required", strings.TrimSpace(def.Meta.Name))
	}
	return validateOperation(def)
}

func validateOperation(def Definition) (Definition, error) {
	name := strings.TrimSpace(def.Meta.Name)
	if name == "" {
		return Definition{}, fmt.Errorf("tool name is required")
	}
	if def.Meta.Name != name || name != strings.ToLower(name) {
		return Definition{}, fmt.Errorf("tool name %q is not canonical", def.Meta.Name)
	}
	owner := strings.TrimSpace(def.Contract.Owner)
	if owner == "" {
		return Definition{}, fmt.Errorf("tool %q subsystem owner is required", name)
	}
	if def.Contract.Owner != owner {
		return Definition{}, fmt.Errorf("tool %q subsystem owner is not canonical", name)
	}
	schema := def.Meta.ArgsSchema
	if len(schema) == 0 {
		return Definition{}, fmt.Errorf("tool %q argument schema is required", name)
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return Definition{}, err
	}
	operation, err := toolcontract.ToolOperation(name, encoded, def.Contract)
	if err != nil {
		return Definition{}, err
	}
	def.Operation = operation
	return def, nil
}

// Meta returns metadata for a registered tool or command operation.
func (r *DefaultRegistry) Meta(name string) (ToolMeta, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	def, ok := r.definitions[name]
	if !ok {
		def, ok = r.operations[name]
	}
	return cloneToolMeta(def.Meta), ok
}

// Operation returns the definition a command program binds: a registered
// tool's or a command operation's.
func (r *DefaultRegistry) Operation(name string) (Definition, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	def, ok := r.definitions[name]
	if !ok {
		def, ok = r.operations[name]
	}
	def.Meta = cloneToolMeta(def.Meta)
	def.Contract = def.Contract.Clone()
	return def, ok
}

// ProgramStageOperation returns the registered operation tool, when it is
// offered for command; a program stage bound to tool runs as it.
func (r *DefaultRegistry) ProgramStageOperation(tool, command string) (Definition, bool) {
	if r == nil || tool == "" {
		return Definition{}, false
	}
	def, ok := r.Operation(tool)
	if !ok {
		return Definition{}, false
	}
	for _, form := range def.Operation.ReadOnlyFacts().Commands {
		if form.Name == command {
			return def, true
		}
	}
	return Definition{}, false
}

// ProgramStageTool is the identity a program stage for command is admitted
// under: tool when the registry offers it for command, and otherwise the
// command itself.
func (r *DefaultRegistry) ProgramStageTool(tool, command string) string {
	if _, ok := r.ProgramStageOperation(tool, command); ok {
		return tool
	}
	return command
}

// SetProgramStageTools records the tool each command a command program
// dispatches natively is bound to. The program surface that dispatches
// reached stages sets it once; its dispatcher binds the same table.
func (r *DefaultRegistry) SetProgramStageTools(stageTools map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stageTools = maps.Clone(stageTools)
	if r.stageTools == nil {
		r.stageTools = map[string]string{}
	}
}

// ProgramStage is the identity a reached program stage for command runs
// under: its bound tool when the registry offers it for command, and otherwise
// the command's own native execution. ok is false when no command program
// dispatches stages through this registry, so the entry runs the stage itself.
func (r *DefaultRegistry) ProgramStage(command string) (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.RLock()
	stageTools := r.stageTools
	r.mu.RUnlock()
	if stageTools == nil {
		return "", false
	}
	return r.ProgramStageTool(stageTools[command], command), true
}

// Definition returns one immutable registry snapshot.
func (r *DefaultRegistry) Definition(name string) (Definition, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	def, ok := r.definitions[name]
	def.Meta = cloneToolMeta(def.Meta)
	def.Contract = def.Contract.Clone()
	return def, ok
}

// ReplacePrefix publishes definitions and source state as one generation.
func (r *DefaultRegistry) ReplacePrefix(prefix string, definitions []Definition, publishState func() error) error {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return fmt.Errorf("tool prefix is required")
	}
	next := make(map[string]Definition, len(definitions))
	for _, candidate := range definitions {
		if r.catalog != nil && toolcontract.IsCommandOperation(candidate.Meta.Name) {
			return fmt.Errorf("operation %q cannot publish a callable handler", candidate.Meta.Name)
		}
		def, err := validateDefinition(candidate)
		if err != nil {
			return err
		}
		name := def.Meta.Name
		if !strings.HasPrefix(name, prefix) {
			return fmt.Errorf("tool %q is outside prefix %q", name, prefix)
		}
		if _, exists := next[name]; exists {
			return fmt.Errorf("duplicate tool definition %q", name)
		}
		def.Meta = cloneToolMeta(def.Meta)
		def.Contract = def.Contract.Clone()
		next[name] = def
	}
	r.dynamicMu.Lock()
	defer r.dynamicMu.Unlock()
	if publishState != nil {
		if err := publishState(); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.definitions {
		if strings.HasPrefix(name, prefix) {
			delete(r.definitions, name)
		}
	}
	for name, def := range next {
		r.definitions[name] = def
	}
	return nil
}

// LeasePrefix prevents a matching dynamic generation from changing until release.
func (r *DefaultRegistry) LeasePrefix(name, prefix string) func() {
	if r == nil || !strings.HasPrefix(strings.TrimSpace(name), strings.TrimSpace(prefix)) {
		return func() {}
	}
	r.dynamicMu.RLock()
	return r.dynamicMu.RUnlock
}

// Run executes a registered tool.
func (r *DefaultRegistry) Run(ctx context.Context, name string, args map[string]any, tctx ToolContext) (string, error) {
	r.mu.RLock()
	def, ok := r.definitions[name]
	r.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("unknown tool: %s", name)
	}
	if tctx.Source.AskMode && !AllowedInAsk(def.Meta) {
		return "", AskModeReject(name)
	}
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerInvoked = true
	}
	return def.Handler(ctx, args, tctx)
}

// List returns registered tool metadata sorted by name.
func (r *DefaultRegistry) List() []ToolMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.definitions))
	for name := range r.definitions {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ToolMeta, 0, len(names))
	for _, name := range names {
		out = append(out, cloneToolMeta(r.definitions[name].Meta))
	}
	return out
}

func cloneToolMeta(meta ToolMeta) ToolMeta {
	meta.ArgsSchema = jsonvalue.CloneMap(meta.ArgsSchema)
	meta.Tags = append([]string(nil), meta.Tags...)
	meta.DescriptionEffects = maps.Clone(meta.DescriptionEffects)
	meta.DescriptionParts = append([]string(nil), meta.DescriptionParts...)
	return meta
}

// ListVisiblePolicy evaluates whether a tool belongs in the LLM schema for a profile.
// Approval rules with effect "ask" still appear on the wire; checkpoints run at invoke.
type ListVisiblePolicy interface {
	platform.PolicyEngine
	EvaluateForList(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error)
}

// EvaluateListVisible returns profile allowlist visibility for tool listing.
func EvaluateListVisible(ctx context.Context, policy platform.PolicyEngine, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	if policy == nil {
		return &platform.PolicyDecision{Allowed: true}, nil
	}
	if lister, ok := policy.(ListVisiblePolicy); ok {
		return lister.EvaluateForList(ctx, eval)
	}
	return policy.Evaluate(ctx, eval)
}
