// Package nativemanifest loads the native tool catalog.
package nativemanifest

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
)

const (
	BatchSerial       = "serial"
	BatchShared       = "shared"
	BatchSameTool     = "same_tool"
	TurnOrderNormal   = "normal"
	TurnOrderLate     = "late"
	TurnOrderTerminal = "terminal"
)

// Outbound screens a catalog tool may name in secret_reference_surface.
const (
	SecretSurfaceCommand     = "command"
	SecretSurfaceTerminal    = "terminal"
	SecretSurfaceHTTPRequest = "http_request"
	SecretSurfaceFile        = "file"
)

// Allowed grant_target_scope values on native-tools.yaml. Omitted means ScopeTool.
const (
	ScopeCommand = "command"
	ScopePath    = "path"
	ScopeTool    = "tool"

	// Live resource facts that add control tools to a compiled surface.
	ResourceFactCommandJobs = "command_jobs"
	ResourceFactTerminals   = "terminals"
	ResourceFactPages       = "pages"
	ResourceFactHeldCalls   = "held_calls"
	ResourceFactWatches     = "watches"
)

// Config holds native tools, the operations command reaches, and their contracts.
type Config struct {
	Native map[string][]string `yaml:"native"`
	// Operations groups native operations that have no callable tool.
	Operations            map[string][]string `yaml:"operations"`
	ApprovalReversibility map[string]string   `yaml:"approval_reversibility"`
	Owner                 map[string]string   `yaml:"owner"`
	BatchPolicy           map[string]string   `yaml:"batch_policy"`
	// BatchOptInArg names the argument that enables sibling concurrency.
	BatchOptInArg         map[string]string   `yaml:"batch_opt_in_arg"`
	BatchConcurrencyLimit map[string]int      `yaml:"batch_concurrency_limit"`
	BatchSerialWhenArg    map[string]string   `yaml:"batch_serial_when_arg"`
	TurnOrder             map[string]string   `yaml:"turn_order"`
	Lifecycle             map[string]string   `yaml:"lifecycle"`
	AskAllowed            []string            `yaml:"ask_allowed"`
	GrantTargetScope      map[string]string   `yaml:"grant_target_scope"`
	RequiresWorkerBranch  []string            `yaml:"requires_worker_branch"`
	SpawnsProcess         []string            `yaml:"spawns_process"`
	ExecutionCapabilities map[string][]string `yaml:"execution_capabilities"`
	Families              map[string][]string `yaml:"families"`
	ResourceImplied       map[string][]string `yaml:"resource_implied"`
	// LaunchersByResource names the tools that start each resource, except held
	// calls, whose launchers are DetachAfterBudget. Read ResourceLaunchers.
	LaunchersByResource map[string][]string `yaml:"resource_launchers"`
	// SurveyNeutral names bookkeeping tools that neither observe nor act.
	SurveyNeutral []string `yaml:"survey_neutral"`
	// ToolClasses lists each tool class's members; ToolClassNames is the closed set.
	ToolClasses map[string][]string `yaml:"tool_classes"`
	// RetiredToolClasses declares the classes a retired tool held when a
	// published build shipped it, so replayed rows keep their meaning.
	RetiredToolClasses map[string][]string `yaml:"retired_tool_classes"`
	// DetachAfterBudget names read-only tools whose call may outlive its foreground wait.
	DetachAfterBudget []string `yaml:"detach_after_budget"`
	// MutatesPath names tools that write a path their own arguments declare.
	MutatesPath []string `yaml:"mutates_path"`
	// MutatesContent names tools whose arguments carry authored file content.
	MutatesContent []string `yaml:"mutates_content"`
	// MultiRoot maps path-handling capabilities to tool ids.
	MultiRoot map[string][]string `yaml:"multi_root"`
	// SessionScope names the session shape each listed tool belongs to.
	SessionScope map[string]string `yaml:"session_scope"`
	// SocketArg names the argument whose AF_UNIX socket the tool dials itself.
	SocketArg map[string]string `yaml:"socket_arg"`
	// SecretReferenceSurface names the outbound screen of each tool that resolves managed-secret references.
	SecretReferenceSurface map[string]string `yaml:"secret_reference_surface"`
	// SecretReferenceArgs names the value slots resolved when SecretReferenceSurface is SecretSurfaceFile.
	SecretReferenceArgs map[string][]string `yaml:"secret_reference_args"`
	// BoundedInProcess names tools whose execution runs synchronously in-process.
	BoundedInProcess []string `yaml:"bounded_in_process"`
	// RetiredToContentContract maps a retired tool to the content contract replacing it.
	RetiredToContentContract map[string]string `yaml:"retired_to_content_contract"`
	// HostProducedTools lists rule-plane tools without model schemas.
	HostProducedTools []string `yaml:"host_produced_tools"`
	// CommandActivity presents executions in command activity rows.
	CommandActivity CommandActivity `yaml:"command_activity"`
	// RuntimeRegisteredPrefixes identify tools registered after boot.
	RuntimeRegisteredPrefixes []string `yaml:"runtime_registered_prefixes"`
	// Properties holds additive per-tool argument and result metadata.
	Properties ToolProperties `yaml:",inline"`
}

// ToolProperties holds additive per-tool argument and result metadata.
type ToolProperties struct {
	// GrantIdentityNeutralArgs names arguments a grant identity ignores.
	GrantIdentityNeutralArgs map[string][]string `yaml:"grant_identity_neutral_args"`
	// RootlessCallArgs names, for a tool callable with no folder attached, the
	// arguments a call may carry and still read no project root.
	RootlessCallArgs map[string][]string `yaml:"rootless_call_args"`
	// ChunkablePayload names tools whose arguments can be split across calls.
	ChunkablePayload []string `yaml:"chunkable_payload"`
	// PaginatedArguments names pagination arguments checked on unpaginated survey overflow.
	PaginatedArguments map[string][]string `yaml:"paginated_arguments"`
	// KeystrokeArg names the argument carrying terminal keystrokes for decoding and masking.
	KeystrokeArg map[string]string `yaml:"keystroke_arg"`
	// DisplayOnlyArgs names arguments omitted from invocation argument digests.
	DisplayOnlyArgs map[string][]string `yaml:"display_only_args"`
}

// Load reads the native tool and operation manifests as one contract set.
func Load() (Config, error) {
	var merged Config
	for _, path := range []config.Rel{config.NativeTools, config.NativeOperations} {
		data, err := config.Read(path)
		if err != nil {
			return Config{}, err
		}
		var part Config
		if err := config.DecodeYAML(data, &part); err != nil {
			return Config{}, err
		}
		if err := merged.absorb(part); err != nil {
			return Config{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return merged, nil
}

// absorb merges one manifest. Grouped lists combine; a name keyed in both
// manifests is an error, because one name has one contract.
func (c *Config) absorb(part Config) error {
	return absorbStruct(reflect.ValueOf(c).Elem(), reflect.ValueOf(part))
}

func absorbStruct(into, from reflect.Value) error {
	for i := range into.NumField() {
		dst, src := into.Field(i), from.Field(i)
		switch dst.Kind() {
		case reflect.Slice:
			dst.Set(reflect.AppendSlice(dst, src))
		case reflect.Map:
			if dst.IsNil() {
				dst.Set(reflect.MakeMap(dst.Type()))
			}
			for _, key := range src.MapKeys() {
				existing, value := dst.MapIndex(key), src.MapIndex(key)
				switch {
				case !existing.IsValid():
					dst.SetMapIndex(key, value)
				case value.Kind() == reflect.Slice:
					dst.SetMapIndex(key, reflect.AppendSlice(existing, value))
				default:
					return fmt.Errorf("%s declared in both manifests", key)
				}
			}
		case reflect.Struct:
			if dst.Type() == reflect.TypeOf(ToolProperties{}) {
				if err := absorbStruct(dst, src); err != nil {
					return err
				}
				continue
			}
			if src.IsZero() {
				continue
			}
			if !dst.IsZero() {
				return fmt.Errorf("%s declared in both manifests", into.Type().Field(i).Name)
			}
			dst.Set(src)
		default:
			return fmt.Errorf("unsupported manifest field kind %s", dst.Kind())
		}
	}
	return nil
}

// AllOperations returns every operation name that has no callable tool, sorted.
func (c Config) AllOperations() []string {
	var out []string
	for _, group := range c.Operations {
		out = append(out, group...)
	}
	sort.Strings(out)
	return out
}

// HasOperation reports whether name is an operation with no callable tool.
func (c Config) HasOperation(name string) bool {
	for _, group := range c.Operations {
		if slices.Contains(group, name) {
			return true
		}
	}
	return false
}

// OperationGroup returns the operations of one family, or nil.
func (c Config) OperationGroup(name string) []string {
	return c.Operations[name]
}

// AllTools returns flattened native tool names.
func (c Config) AllTools() []string {
	var out []string
	for _, group := range c.Native {
		out = append(out, group...)
	}
	return out
}

// KnownTool includes both native and approval-catalog tools.
func (c Config) KnownTool(name string) bool {
	if c.HasTool(name) {
		return true
	}
	_, ok := c.Reversibility(name)
	return ok
}

// HasTool reports whether name is listed in the manifest.
func (c Config) HasTool(name string) bool {
	for _, group := range c.Native {
		for _, tool := range group {
			if tool == name {
				return true
			}
		}
	}
	return false
}

// NativeToolNames returns every tool the native.* groups declare, sorted.
func (c Config) NativeToolNames() []string {
	var out []string
	for _, group := range c.Native {
		for _, tool := range group {
			if tool = strings.TrimSpace(tool); tool != "" {
				out = append(out, tool)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Group returns tools in a native.* family (e.g. "filesystem", "terminal"), or nil.
func (c Config) Group(name string) []string {
	if c.Native == nil {
		return nil
	}
	return c.Native[name]
}

// Reversibility returns the approval class of a tool or native operation.
func (c Config) Reversibility(name string) (string, bool) {
	tier, ok := c.ApprovalReversibility[name]
	return tier, ok
}

// classifiedNames lists every tool and native operation with an approval class.
func (c Config) classifiedNames() []string {
	out := make([]string, 0, len(c.ApprovalReversibility))
	for name := range c.ApprovalReversibility {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ValidateApprovalReversibility checks every tool's and operation's approval class.
func (c Config) ValidateApprovalReversibility() error {
	if len(c.ApprovalReversibility) == 0 {
		return fmt.Errorf("approval_reversibility map is empty")
	}
	var both []string
	for _, name := range c.AllOperations() {
		if c.HasTool(name) {
			both = append(both, name)
		}
	}
	if len(both) > 0 {
		return fmt.Errorf("names listed as both tool and operation: %s", strings.Join(both, ", "))
	}
	var missing []string
	for _, tool := range append(c.AllTools(), c.AllOperations()...) {
		if _, ok := c.Reversibility(tool); !ok {
			missing = append(missing, tool)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("native tools missing approval_reversibility: %s", strings.Join(missing, ", "))
	}
	var bad []string
	for _, tool := range c.classifiedNames() {
		tier, _ := c.Reversibility(tool)
		switch tier {
		case TierReversible, TierRecoverable, TierIrreversible:
		default:
			bad = append(bad, fmt.Sprintf("%s=%q", tool, tier))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("invalid approval_reversibility values: %s", strings.Join(bad, ", "))
	}
	return nil
}

func validResourceFact(value string) bool {
	switch value {
	case ResourceFactCommandJobs, ResourceFactTerminals, ResourceFactPages, ResourceFactHeldCalls, ResourceFactWatches:
		return true
	default:
		return false
	}
}

// ValidateFamilies checks control-family membership and resource-implied facts.
func (c Config) ValidateFamilies() error {
	if len(c.Families) == 0 {
		return fmt.Errorf("families map is empty")
	}
	known := c.KnownTool
	memberFamily := map[string]string{}
	var faults []string
	for family, members := range c.Families {
		family = strings.TrimSpace(family)
		if family == "" {
			faults = append(faults, "empty family id")
			continue
		}
		if len(members) == 0 {
			faults = append(faults, family+" has no members")
			continue
		}
		seen := map[string]struct{}{}
		for _, member := range members {
			member = strings.TrimSpace(member)
			if member == "" {
				faults = append(faults, family+" has an empty member")
				continue
			}
			if _, dup := seen[member]; dup {
				faults = append(faults, family+" duplicate member "+member)
				continue
			}
			seen[member] = struct{}{}
			if !known(member) {
				faults = append(faults, family+" unknown member "+member)
			}
			if other, ok := memberFamily[member]; ok {
				faults = append(faults, member+" in families "+other+" and "+family)
			}
			memberFamily[member] = family
		}
	}
	for fact, tools := range c.ResourceImplied {
		if !validResourceFact(fact) {
			faults = append(faults, "resource_implied unknown fact "+fact)
		}
		if len(tools) == 0 {
			faults = append(faults, "resource_implied "+fact+" has no tools")
		}
		if err := validateToolList("resource_implied."+fact, tools, known); err != nil {
			faults = append(faults, err.Error())
		}
	}
	faults = append(faults, c.resourceLauncherFaults(known)...)
	if len(faults) == 0 {
		faults = resourceControlFaults(c.ResourceImplied, memberFamily, c.Families)
	}
	if len(faults) > 0 {
		sort.Strings(faults)
		return fmt.Errorf("invalid families: %s", strings.Join(faults, "; "))
	}
	return nil
}

// resourceLauncherFaults requires every resource with controls to name a tool
// that starts it, and no tool to control the resource it starts.
func (c Config) resourceLauncherFaults(known func(string) bool) []string {
	var faults []string
	for fact := range c.LaunchersByResource {
		if fact == ResourceFactHeldCalls {
			faults = append(faults, "resource_launchers "+fact+" is declared by detach_after_budget")
		}
		if _, ok := c.ResourceImplied[fact]; !ok {
			faults = append(faults, "resource_launchers "+fact+" has no resource_implied controls")
		}
	}
	for fact, controls := range c.ResourceImplied {
		launchers := c.ResourceLaunchers(fact)
		if len(launchers) == 0 {
			faults = append(faults, "resource_implied "+fact+" has no launcher")
		}
		if err := validateToolList("resource_launchers."+fact, launchers, known); err != nil {
			faults = append(faults, err.Error())
		}
		for _, launcher := range launchers {
			if slices.Contains(controls, launcher) {
				faults = append(faults, "resource_launchers "+fact+" names its own control "+launcher)
			}
		}
	}
	return faults
}

// resourceControlFaults requires each resource's own controls to be exactly
// one family, so loading any control loads them all and never the launcher.
func resourceControlFaults(implied map[string][]string, memberFamily map[string]string, families map[string][]string) []string {
	var faults []string
	exclusive := ExclusiveImplied(implied)
	for fact := range implied {
		controls := exclusive[fact]
		if len(controls) == 0 {
			faults = append(faults, "resource_implied "+fact+" has no exclusive controls")
			continue
		}
		owner := memberFamily[controls[0]]
		if owner == "" || len(families[owner]) != len(controls) {
			faults = append(faults, "resource_implied "+fact+" controls "+strings.Join(controls, ",")+" are not exactly one family")
			continue
		}
		for _, tool := range controls[1:] {
			if memberFamily[tool] != owner {
				faults = append(faults, "resource_implied "+fact+" controls "+strings.Join(controls, ",")+" are not exactly one family")
				break
			}
		}
	}
	return faults
}

// ExclusiveImplied returns, per resource fact, the sorted tools no other fact
// implies. Tools shared across resources, such as wait, are not controls.
func ExclusiveImplied(implied map[string][]string) map[string][]string {
	count := map[string]int{}
	for _, tools := range implied {
		for _, tool := range tools {
			count[strings.TrimSpace(tool)]++
		}
	}
	out := map[string][]string{}
	for fact, tools := range implied {
		for _, tool := range tools {
			tool = strings.TrimSpace(tool)
			if tool != "" && count[tool] == 1 {
				out[fact] = append(out[fact], tool)
			}
		}
		sort.Strings(out[fact])
	}
	return out
}

// executionCapabilities is the closed execution capability vocabulary. A
// protected capability changes state outside the sandbox, so a tool declaring
// it may not be ask_allowed.
var executionCapabilities = map[string]struct{ protected bool }{
	"host_resource":       {},
	"socket":              {},
	"process_control":     {protected: true},
	"credential_store":    {protected: true},
	"host_execution":      {protected: true},
	"direct_ip":           {},
	"local_listen":        {},
	"loopback_connect":    {},
	"terminal_capture":    {},
	"write_root":          {protected: true},
	"read_path":           {},
	"package_execution":   {},
	"held_terminal_input": {},
	"file_change":         {protected: true},
}

func validExecutionCapability(value string) bool {
	_, ok := executionCapabilities[value]
	return ok
}

func validTurnOrder(value string) bool {
	switch value {
	case TurnOrderNormal, TurnOrderLate, TurnOrderTerminal:
		return true
	default:
		return false
	}
}

func validBatchPolicy(value string) bool {
	switch value {
	case BatchSerial, BatchShared, BatchSameTool:
		return true
	default:
		return false
	}
}

func validLifecycle(value string) bool {
	switch value {
	case LifecycleReadOnly, LifecycleDBTransaction, LifecycleJournaledMutation,
		LifecycleDurableJob, LifecycleEffectAttempt, LifecycleEphemeralControl:
		return true
	default:
		return false
	}
}

// ValidateGrantTargetScopes validates scope values and referenced tools.
func (c Config) ValidateGrantTargetScopes(known func(string) bool) error {
	var bad []string
	for tool, scope := range c.GrantTargetScope {
		switch scope {
		case ScopeCommand, ScopePath, ScopeTool:
		default:
			bad = append(bad, fmt.Sprintf("%s=%q", tool, scope))
		}
		if known != nil && !known(tool) {
			bad = append(bad, fmt.Sprintf("%s (unknown tool)", tool))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("invalid grant_target_scope entries: %s", strings.Join(bad, ", "))
	}
	return nil
}

// CommandScopedTools returns tools limited to exact-command approvals.
func (c Config) CommandScopedTools() []string {
	var out []string
	for tool, scope := range c.GrantTargetScope {
		if scope == ScopeCommand {
			out = append(out, tool)
		}
	}
	sort.Strings(out)
	return out
}

// PathScopedTools returns sorted tool ids whose host grant predicate targets a path.
func (c Config) PathScopedTools() []string {
	var out []string
	for tool, scope := range c.GrantTargetScope {
		if scope == ScopePath {
			out = append(out, tool)
		}
	}
	sort.Strings(out)
	return out
}

// WorkerBranchTools returns sorted tool ids that require a private write-worker branch.
func (c Config) WorkerBranchTools() []string {
	out := append([]string(nil), c.RequiresWorkerBranch...)
	sort.Strings(out)
	return out
}

// ProcessSpawningTools returns sorted tool ids that may create a subprocess.
func (c Config) ProcessSpawningTools() []string {
	out := append([]string(nil), c.SpawnsProcess...)
	sort.Strings(out)
	return out
}

// PathMutatingTools returns sorted tool ids that write a declared path.
func (c Config) PathMutatingTools() []string {
	out := append([]string(nil), c.MutatesPath...)
	sort.Strings(out)
	return out
}

// ValidateMutatesPath checks known tool names and uniqueness.
func (c Config) ValidateMutatesPath(known func(string) bool) error {
	if len(c.MutatesPath) == 0 {
		return fmt.Errorf("mutates_path is empty")
	}
	return validateToolList("mutates_path", c.MutatesPath, known)
}

// ContentMutatingTools returns sorted tool ids whose arguments carry authored
// file content.
func (c Config) ContentMutatingTools() []string {
	out := append([]string(nil), c.MutatesContent...)
	sort.Strings(out)
	return out
}

// ValidateMutatesContent validates content writers as path writers.
func (c Config) ValidateMutatesContent(known func(string) bool) error {
	if len(c.MutatesContent) == 0 {
		return fmt.Errorf("mutates_content is empty")
	}
	if err := validateToolList("mutates_content", c.MutatesContent, known); err != nil {
		return err
	}
	pathMutating := make(map[string]struct{}, len(c.MutatesPath))
	for _, tool := range c.MutatesPath {
		pathMutating[strings.TrimSpace(tool)] = struct{}{}
	}
	var orphans []string
	for _, tool := range c.MutatesContent {
		if _, ok := pathMutating[strings.TrimSpace(tool)]; !ok {
			orphans = append(orphans, tool)
		}
	}
	if len(orphans) > 0 {
		sort.Strings(orphans)
		return fmt.Errorf("mutates_content names %s, which mutates_path does not: "+
			"a tool that authors file content also writes a path",
			strings.Join(orphans, ", "))
	}
	return nil
}

// HasHostProducedTool reports whether name is a host-produced tool identity.
// These carry no schema, so HasTool does not find them.
func (c Config) HasHostProducedTool(name string) bool {
	name = strings.TrimSpace(name)
	for _, tool := range c.HostProducedTools {
		if tool == name {
			return true
		}
	}
	return false
}

// ValidateChunkablePayload checks known tool names and uniqueness.
func (c Config) ValidateChunkablePayload(known func(string) bool) error {
	return validateToolList("chunkable_payload", c.Properties.ChunkablePayload, known)
}

// ValidateSurveyNeutral checks known tool names and uniqueness.
func (c Config) ValidateSurveyNeutral(known func(string) bool) error {
	return validateToolList("survey_neutral", c.SurveyNeutral, known)
}

// ValidateBoundedInProcess checks known tool names and uniqueness.
func (c Config) ValidateBoundedInProcess(known func(string) bool) error {
	return validateToolList("bounded_in_process", c.BoundedInProcess, known)
}

// ValidateDetachAfterBudget checks known tool names and that each is read-only:
// an attempted or journaled effect cannot outlive the turn that records it.
func (c Config) ValidateDetachAfterBudget(known func(string) bool) error {
	if err := validateToolList("detach_after_budget", c.DetachAfterBudget, known); err != nil {
		return err
	}
	var bad []string
	for _, tool := range c.DetachAfterBudget {
		tool = strings.TrimSpace(tool)
		if c.Lifecycle[tool] != LifecycleReadOnly {
			bad = append(bad, tool)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("detach_after_budget entries must be read_only: %s", strings.Join(bad, ", "))
	}
	return nil
}

func validateToolArg(field string, entries map[string]string, known func(string) bool) error {
	for tool, arg := range entries {
		if !known(strings.TrimSpace(tool)) {
			return fmt.Errorf("%s: unknown tool %q", field, tool)
		}
		if strings.TrimSpace(arg) == "" {
			return fmt.Errorf("%s[%s]: empty argument name", field, tool)
		}
	}
	return nil
}

func validateToolArgList(field string, entries map[string][]string, known func(string) bool) error {
	for tool, args := range entries {
		tool = strings.TrimSpace(tool)
		if !known(tool) {
			return fmt.Errorf("%s: unknown tool %q", field, tool)
		}
		if len(args) == 0 {
			return fmt.Errorf("%s[%s]: requires at least one argument", field, tool)
		}
		seen := map[string]bool{}
		for _, arg := range args {
			arg = strings.TrimSpace(arg)
			if arg == "" {
				return fmt.Errorf("%s[%s]: empty argument name", field, tool)
			}
			if seen[arg] {
				return fmt.Errorf("%s[%s]: duplicate argument %q", field, tool, arg)
			}
			seen[arg] = true
		}
	}
	return nil
}

// ValidateSocketArg checks known tool names and non-empty argument names.
func (c Config) ValidateSocketArg(known func(string) bool) error {
	return validateToolArg("socket_arg", c.SocketArg, known)
}

// ValidatePaginatedArguments checks known tool names and non-empty unique pagination argument names.
func (c Config) ValidatePaginatedArguments(known func(string) bool) error {
	return validateToolArgList("paginated_arguments", c.Properties.PaginatedArguments, known)
}

// ValidateKeystrokeArg checks known tool names and non-empty keystroke argument names.
func (c Config) ValidateKeystrokeArg(known func(string) bool) error {
	return validateToolArg("keystroke_arg", c.Properties.KeystrokeArg, known)
}

// ValidateDisplayOnlyArgs checks known tool names and non-empty unique display-only argument names.
func (c Config) ValidateDisplayOnlyArgs(known func(string) bool) error {
	return validateToolArgList("display_only_args", c.Properties.DisplayOnlyArgs, known)
}

// ValidateSecretReferenceSurface checks known tool names and closed surface values.
func (c Config) ValidateSecretReferenceSurface(known func(string) bool) error {
	for tool, surface := range c.SecretReferenceSurface {
		if !known(strings.TrimSpace(tool)) {
			return fmt.Errorf("secret_reference_surface: unknown tool %q", tool)
		}
		switch strings.TrimSpace(surface) {
		case SecretSurfaceCommand, SecretSurfaceTerminal, SecretSurfaceHTTPRequest, SecretSurfaceFile:
		default:
			return fmt.Errorf("secret_reference_surface[%s]: unknown surface %q", tool, surface)
		}
	}
	return nil
}

// ValidateSecretReferenceArgs verifies that argument-scoped secret resolution is configured
// only for known tools on the file secret-reference surface.
func (c Config) ValidateSecretReferenceArgs(known func(string) bool) error {
	for tool, args := range c.SecretReferenceArgs {
		tool = strings.TrimSpace(tool)
		if !known(tool) {
			return fmt.Errorf("secret_reference_args: unknown tool %q", tool)
		}
		if c.SecretReferenceSurface[tool] != SecretSurfaceFile {
			return fmt.Errorf("secret_reference_args[%s]: tool must have secret_reference_surface: %s", tool, SecretSurfaceFile)
		}
		if len(args) == 0 {
			return fmt.Errorf("secret_reference_args[%s]: requires at least one argument slot", tool)
		}
	}
	return nil
}

// Session shapes a tool may be restricted to.
const (
	SessionScopeWorkerChild = "worker_child"
	SessionScopeAddressed   = "addressed_session"
)

// sessionScopeValues is the closed vocabulary of session shapes.
var sessionScopeValues = []string{SessionScopeWorkerChild, SessionScopeAddressed}

// ValidateSessionScope checks known tool names and closed scope values.
func (c Config) ValidateSessionScope(known func(string) bool) error {
	allowed := make(map[string]bool, len(sessionScopeValues))
	for _, v := range sessionScopeValues {
		allowed[v] = true
	}
	for tool, scope := range c.SessionScope {
		if !known(strings.TrimSpace(tool)) {
			return fmt.Errorf("session_scope: unknown tool %q", tool)
		}
		if !allowed[strings.TrimSpace(scope)] {
			return fmt.Errorf("session_scope[%s]: scope %q not in %s",
				tool, scope, strings.Join(sessionScopeValues, ", "))
		}
	}
	return nil
}

// ValidateSpawnsProcess checks known tool names and uniqueness.
func (c Config) ValidateSpawnsProcess(known func(string) bool) error {
	return validateToolList("spawns_process", c.SpawnsProcess, known)
}

// validateToolList rejects empty, duplicate, and unknown tools.
func validateToolList(field string, tools []string, known func(string) bool) error {
	seen := map[string]struct{}{}
	var bad []string
	for _, tool := range tools {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			bad = append(bad, "(empty)")
			continue
		}
		if _, duplicate := seen[tool]; duplicate {
			bad = append(bad, tool+" (duplicate)")
			continue
		}
		seen[tool] = struct{}{}
		if known != nil && !known(tool) {
			bad = append(bad, tool+" (unknown tool)")
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("invalid %s entries: %s", field, strings.Join(bad, ", "))
	}
	return nil
}

// ValidateGrantIdentityNeutralArgs validates ignored grant-identity arguments.
func (c Config) ValidateGrantIdentityNeutralArgs(known func(string) bool) error {
	return validateToolArgMap("grant_identity_neutral_args", c.Properties.GrantIdentityNeutralArgs, known)
}

// ValidateRootlessCallArgs validates the arguments a rootless call may carry.
func (c Config) ValidateRootlessCallArgs(known func(string) bool) error {
	return validateToolArgMap("rootless_call_args", c.Properties.RootlessCallArgs, known)
}

func validateToolArgMap(field string, table map[string][]string, known func(string) bool) error {
	var bad []string
	for tool, args := range table {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			bad = append(bad, "(empty tool)")
			continue
		}
		if known != nil && !known(tool) {
			bad = append(bad, tool+" (unknown tool)")
		}
		if len(args) == 0 {
			bad = append(bad, tool+" (no arguments)")
		}
		seen := map[string]struct{}{}
		for _, arg := range args {
			arg = strings.TrimSpace(arg)
			if arg == "" {
				bad = append(bad, tool+" (empty argument)")
				continue
			}
			if _, dup := seen[arg]; dup {
				bad = append(bad, tool+" duplicate argument "+arg)
				continue
			}
			seen[arg] = struct{}{}
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("invalid %s entries: %s", field, strings.Join(bad, ", "))
	}
	return nil
}

// GrantIdentityNeutralArgRows returns the sorted tool → sorted-argument table.
func (c Config) GrantIdentityNeutralArgRows() []ToolArgRow {
	return toolArgRows(c.Properties.GrantIdentityNeutralArgs)
}

// RootlessCallArgRows returns the sorted tool → sorted-argument table.
func (c Config) RootlessCallArgRows() []ToolArgRow { return toolArgRows(c.Properties.RootlessCallArgs) }

func toolArgRows(table map[string][]string) []ToolArgRow {
	rows := make([]ToolArgRow, 0, len(table))
	for tool, args := range table {
		sorted := append([]string(nil), args...)
		sort.Strings(sorted)
		rows = append(rows, ToolArgRow{Tool: tool, Args: sorted})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Tool < rows[j].Tool })
	return rows
}

// ToolArgRow is one tool's argument set in a per-tool argument table.
type ToolArgRow struct {
	Tool string
	Args []string
}

// ValidateRequiresWorkerBranch checks known tool names and uniqueness.
func (c Config) ValidateRequiresWorkerBranch(known func(string) bool) error {
	seen := map[string]struct{}{}
	var bad []string
	for _, tool := range c.RequiresWorkerBranch {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			bad = append(bad, "(empty)")
			continue
		}
		if _, dup := seen[tool]; dup {
			bad = append(bad, tool+" (duplicate)")
			continue
		}
		seen[tool] = struct{}{}
		if known != nil && !known(tool) {
			bad = append(bad, tool+" (unknown tool)")
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("invalid requires_worker_branch entries: %s", strings.Join(bad, ", "))
	}
	return nil
}

// ToolsByTier returns sorted tool ids for each locked tier value.
func (c Config) ToolsByTier() (reversible, recoverable, irreversible []string) {
	return c.namesByTier(false)
}

// OperationsByTier returns sorted native operation ids for each locked tier value.
func (c Config) OperationsByTier() (reversible, recoverable, irreversible []string) {
	return c.namesByTier(true)
}

func (c Config) namesByTier(operations bool) (reversible, recoverable, irreversible []string) {
	for tool, tier := range c.ApprovalReversibility {
		if c.HasOperation(tool) != operations {
			continue
		}
		switch tier {
		case TierReversible:
			reversible = append(reversible, tool)
		case TierRecoverable:
			recoverable = append(recoverable, tool)
		case TierIrreversible:
			irreversible = append(irreversible, tool)
		}
	}
	sort.Strings(reversible)
	sort.Strings(recoverable)
	sort.Strings(irreversible)
	return reversible, recoverable, irreversible
}

// FamilyIDs returns sorted control-family identifiers.
func (c Config) FamilyIDs() []string {
	out := make([]string, 0, len(c.Families))
	for id := range c.Families {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// FamilyMembers returns a copy of one family's members in catalog order.
func (c Config) FamilyMembers(id string) []string {
	return append([]string(nil), c.Families[id]...)
}

// ResourceImpliedFacts returns sorted live-resource fact keys.
func (c Config) ResourceImpliedFacts() []string {
	out := make([]string, 0, len(c.ResourceImplied))
	for fact := range c.ResourceImplied {
		out = append(out, fact)
	}
	sort.Strings(out)
	return out
}

// ResourceImpliedTools returns a copy of the control tools for one live-resource fact.
func (c Config) ResourceImpliedTools(fact string) []string {
	return append([]string(nil), c.ResourceImplied[fact]...)
}

// ResourceLaunchers returns a copy of the tools that start one live resource.
func (c Config) ResourceLaunchers(fact string) []string {
	if fact == ResourceFactHeldCalls {
		return append([]string(nil), c.DetachAfterBudget...)
	}
	return append([]string(nil), c.LaunchersByResource[fact]...)
}

// multiRootCapabilities is the closed set of multi-root capability ids, ordered
// from no path surface to the widest.
var multiRootCapabilities = []string{"none", "path", "discovery", "command"}

// MultiRootTools returns tool id -> multi-root capability id.
func (c Config) MultiRootTools() map[string]string {
	out := make(map[string]string)
	for capability, tools := range c.MultiRoot {
		for _, tool := range tools {
			out[strings.TrimSpace(tool)] = strings.TrimSpace(capability)
		}
	}
	return out
}

// ValidateMultiRoot rejects unknown or duplicate tool classifications.
func (c Config) ValidateMultiRoot(known func(string) bool) error {
	if len(c.MultiRoot) == 0 {
		return fmt.Errorf("multi_root is empty")
	}
	valid := make(map[string]struct{}, len(multiRootCapabilities))
	for _, id := range multiRootCapabilities {
		valid[id] = struct{}{}
	}
	capabilities := make([]string, 0, len(c.MultiRoot))
	for capability := range c.MultiRoot {
		capabilities = append(capabilities, capability)
	}
	sort.Strings(capabilities)

	assigned := map[string]string{}
	var bad []string
	for _, capability := range capabilities {
		if _, ok := valid[strings.TrimSpace(capability)]; !ok {
			bad = append(bad, fmt.Sprintf("%s (unknown capability; want one of %s)",
				capability, strings.Join(multiRootCapabilities, ", ")))
			continue
		}
		if err := validateToolList("multi_root."+capability, c.MultiRoot[capability], known); err != nil {
			return err
		}
		for _, tool := range c.MultiRoot[capability] {
			tool = strings.TrimSpace(tool)
			if prior, dup := assigned[tool]; dup {
				bad = append(bad, fmt.Sprintf("%s (classified %s and %s)", tool, prior, capability))
				continue
			}
			assigned[tool] = capability
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("invalid multi_root entries: %s", strings.Join(bad, ", "))
	}
	// Completeness across the whole boot surface needs the registry and stays a
	// contract test; a tool this file declares is one it can insist on here.
	var unclassified []string
	for _, tool := range c.NativeToolNames() {
		if _, ok := assigned[tool]; !ok {
			unclassified = append(unclassified, tool)
		}
	}
	if len(unclassified) > 0 {
		sort.Strings(unclassified)
		return fmt.Errorf("native tools missing from multi_root: %s", strings.Join(unclassified, ", "))
	}
	return nil
}
