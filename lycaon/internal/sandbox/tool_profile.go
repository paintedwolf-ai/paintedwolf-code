package sandbox

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/watchkind"
	"gopkg.in/yaml.v3"
)

// ToolProfile is a loaded tool permission profile.
type ToolProfile struct {
	ID          string
	Description string
	Tools       map[string]bool
	// StickyTools always load their schemas.
	StickyTools map[string]bool
	// DeferredTools load their schemas through request_tools.
	DeferredTools   map[string]bool
	DenyTools       []string
	MCPDeny         []string
	ReadGlobs       []string
	WriteGlobs      []string
	WaitConditions  []string
	WatchConditions []string
	CommandEffects  toolcontract.CommandEffects
	// MergeReconcileWrites lets the profile write the paths an overlay
	// promotion registered as conflicts for its session, outside WriteGlobs.
	MergeReconcileWrites bool
	// Records narrows which of the five closed record kinds this profile reads.
	// Nil (omitted in YAML) means all five kinds.
	Records []recordrelations.Kind
	// RecordWrites lists the record kinds this profile may write as an explicit
	// ceiling; every kind must be among Records. Absent or empty confers no
	// write authority (explicit grants supersede default write assumptions).
	RecordWrites []recordrelations.Kind
	// RecordWriteOperations optionally narrows authorized writes to an explicit
	// allowlist subset of catalog operation IDs within RecordWrites.
	RecordWriteOperations []string
	// DenyRecordWriteOperations lists catalog operation IDs explicitly withheld
	// from this profile (including operations translated at load from released
	// deny_tools selectors such as handoff_*).
	DenyRecordWriteOperations []string
	CommandScope              recordrelations.CommandScope
	RootRelations             []string
}

// AllowsRecordKind reports whether the profile's records declaration includes kind.
// An omitted records field (nil) allows all five closed record kinds.
func (p ToolProfile) AllowsRecordKind(kind recordrelations.Kind) bool {
	if p.Records == nil {
		return recordrelations.ValidKind(kind)
	}
	return slices.Contains(p.Records, kind)
}

// ToolDeferred reports whether toolName loads on demand. Exact entries win
// over patterns; sticky wins over deferred when both patterns match.
func (p ToolProfile) ToolDeferred(toolName string) bool {
	if p.ToolSticky(toolName) {
		return false
	}
	if p.DeferredTools[toolName] {
		return true
	}
	for pattern := range p.DeferredTools {
		if matchToolPattern(pattern, toolName) {
			return true
		}
	}
	return false
}

// ToolSticky reports whether toolName's schema is always present.
func (p ToolProfile) ToolSticky(toolName string) bool {
	if p.StickyTools[toolName] {
		return true
	}
	for pattern := range p.StickyTools {
		if matchToolPattern(pattern, toolName) {
			return true
		}
	}
	return false
}

// ToolDenied reports whether an explicit deny pattern removes toolName.
func (p ToolProfile) ToolDenied(toolName string) bool {
	for _, pattern := range p.DenyTools {
		if matchToolPattern(pattern, toolName) {
			return true
		}
	}
	return false
}

// ToolAllowed reports whether the profile's enumerated allowlist contains toolName.
func (p ToolProfile) ToolAllowed(toolName string) bool {
	if p.ToolDenied(toolName) {
		return false
	}
	if p.Tools[toolName] {
		return true
	}
	for pattern, allowed := range p.Tools {
		if allowed && matchToolPattern(pattern, toolName) {
			return true
		}
	}
	return false
}

// ToolMode controls when an allowed tool schema loads.
type ToolMode struct {
	Sticky bool
}

func (m *ToolMode) UnmarshalYAML(node *yaml.Node) error {
	var b bool
	if err := node.Decode(&b); err == nil {
		if !b {
			return fmt.Errorf("tools are denied by default — omit the entry instead of listing it false (use deny_tools to override an allow pattern)")
		}
		*m = ToolMode{}
		return nil
	}
	var s string
	if err := node.Decode(&s); err != nil || s != "sticky" {
		return fmt.Errorf("tool value must be \"sticky\" (schema upfront) or true (deferred)")
	}
	*m = ToolMode{Sticky: true}
	return nil
}

type toolProfileFile struct {
	ID                        string                            `yaml:"id"`
	Description               string                            `yaml:"description"`
	Tools                     map[string]ToolMode               `yaml:"tools"`
	DenyTools                 []string                          `yaml:"deny_tools"`
	MCPDeny                   []string                          `yaml:"mcp_deny"`
	ReadScope                 string                            `yaml:"read_scope"`
	WriteScope                string                            `yaml:"write_scope"`
	ReadScopes                []string                          `yaml:"read_scopes"`
	WriteScopes               []string                          `yaml:"write_scopes"`
	WaitConditions            []string                          `yaml:"wait_conditions"`
	WatchConditions           []string                          `yaml:"watch_conditions"`
	CommandEffects            []toolcontract.CommandEffectClass `yaml:"command_effects"`
	MergeReconcileWrites      bool                              `yaml:"merge_reconcile_writes"`
	Records                   []recordrelations.Kind            `yaml:"records"`
	RecordWrites              []recordrelations.Kind            `yaml:"record_writes"`
	RecordWriteOperations     []string                          `yaml:"record_write_operations"`
	DenyRecordWriteOperations []string                          `yaml:"deny_record_write_operations"`
	CommandScope              recordrelations.CommandScope      `yaml:"command_scope"`
	RootRelations             []string                          `yaml:"root_relations"`
}

// ParseToolProfile parses profile YAML and resolves read_scope / write_scope via scopes.
func ParseToolProfile(data []byte, scopes PathScopeRegistry) (ToolProfile, error) {
	var raw toolProfileFile
	if err := config.DecodeYAML(data, &raw); err != nil {
		return ToolProfile{}, err
	}
	if raw.ID == "" {
		return ToolProfile{}, fmt.Errorf("tool profile missing id")
	}
	effects, err := toolcontract.NewCommandEffects(raw.CommandEffects...)
	if err != nil {
		return ToolProfile{}, fmt.Errorf("profile %q command effects: %w", raw.ID, err)
	}
	readGlobs, writeGlobs, err := resolveProfileScopes(raw, scopes)
	if err != nil {
		return ToolProfile{}, err
	}
	tools := make(map[string]bool, len(raw.Tools))
	var sticky, deferred map[string]bool
	for name, mode := range raw.Tools {
		tools[name] = true
		if mode.Sticky {
			if sticky == nil {
				sticky = make(map[string]bool)
			}
			sticky[name] = true
		} else {
			if deferred == nil {
				deferred = make(map[string]bool)
			}
			deferred[name] = true
		}
	}
	if deferred["request_tools"] {
		return ToolProfile{}, fmt.Errorf("profile %q: request_tools is the deferral recovery path and cannot itself defer — mark it sticky or omit it", raw.ID)
	}
	if err := validateWaitConditions(raw.ID, tools, raw.WaitConditions); err != nil {
		return ToolProfile{}, err
	}
	if err := validateWatchConditions(raw.ID, tools, raw.WatchConditions); err != nil {
		return ToolProfile{}, err
	}
	if err := validateRecordsContract(raw.ID, raw.Records, raw.RecordWrites, raw.CommandScope, raw.RootRelations); err != nil {
		return ToolProfile{}, err
	}
	// Deferred profiles require request_tools.
	if len(deferred) > 0 && !tools["request_tools"] {
		tools["request_tools"] = true
		if sticky == nil {
			sticky = make(map[string]bool)
		}
		sticky["request_tools"] = true
	}
	// Preserve explicit empty slices ([]Kind{}) distinctly from omitted (nil).
	records := slices.Clone(raw.Records)
	recordWrites := slices.Clone(raw.RecordWrites)
	recordWriteOps := slices.Clone(raw.RecordWriteOperations)
	denyRecordWriteOps := slices.Clone(raw.DenyRecordWriteOperations)
	return ToolProfile{
		ID:                        raw.ID,
		Description:               raw.Description,
		Tools:                     tools,
		StickyTools:               sticky,
		DeferredTools:             deferred,
		DenyTools:                 raw.DenyTools,
		MCPDeny:                   raw.MCPDeny,
		ReadGlobs:                 readGlobs,
		WriteGlobs:                writeGlobs,
		WaitConditions:            append([]string(nil), raw.WaitConditions...),
		WatchConditions:           append([]string(nil), raw.WatchConditions...),
		CommandEffects:            effects,
		MergeReconcileWrites:      raw.MergeReconcileWrites,
		Records:                   records,
		RecordWrites:              recordWrites,
		RecordWriteOperations:     recordWriteOps,
		DenyRecordWriteOperations: denyRecordWriteOps,
		CommandScope:              raw.CommandScope,
		RootRelations:             append([]string(nil), raw.RootRelations...),
	}, nil
}

func validateRecordsContract(profileID string, records, recordWrites []recordrelations.Kind, scope recordrelations.CommandScope, rootRelations []string) error {
	if !recordrelations.ValidCommandScope(scope) {
		return fmt.Errorf("profile %q has unknown command_scope %q", profileID, scope)
	}
	if len(rootRelations) > 0 && scope != recordrelations.CommandScopeRecords {
		return fmt.Errorf("profile %q declares root_relations without command_scope: records", profileID)
	}
	seenKind := map[recordrelations.Kind]bool{}
	for _, k := range records {
		if !recordrelations.ValidKind(k) {
			return fmt.Errorf("profile %q has unknown record kind %q", profileID, k)
		}
		if seenKind[k] {
			return fmt.Errorf("profile %q repeats record kind %q", profileID, k)
		}
		seenKind[k] = true
	}
	seenWriteKind := map[recordrelations.Kind]bool{}
	for _, k := range recordWrites {
		if !recordrelations.ValidKind(k) {
			return fmt.Errorf("profile %q has unknown record_writes kind %q", profileID, k)
		}
		if seenWriteKind[k] {
			return fmt.Errorf("profile %q repeats record_writes kind %q", profileID, k)
		}
		if records != nil && !seenKind[k] {
			return fmt.Errorf("profile %q record_writes kind %q is not in records", profileID, k)
		}
		seenWriteKind[k] = true
	}
	seenOwner := map[string]bool{}
	for _, owner := range rootRelations {
		if !recordrelations.ValidOwner(owner) {
			return fmt.Errorf("profile %q has unknown root_relations owner %q", profileID, owner)
		}
		if seenOwner[owner] {
			return fmt.Errorf("profile %q repeats root_relations owner %q", profileID, owner)
		}
		seenOwner[owner] = true
	}
	return nil
}

func validateWaitConditions(profileID string, tools map[string]bool, conditions []string) error {
	if len(conditions) > 0 && !tools["wait"] {
		return fmt.Errorf("profile %q declares wait_conditions without the wait tool", profileID)
	}
	seen := make(map[string]struct{}, len(conditions))
	for _, condition := range conditions {
		condition = strings.TrimSpace(condition)
		if k, ok := watchkind.Lookup(condition); !ok || !k.Wait {
			return fmt.Errorf("profile %q has unknown wait condition %q", profileID, condition)
		}
		if _, duplicate := seen[condition]; duplicate {
			return fmt.Errorf("profile %q repeats wait condition %q", profileID, condition)
		}
		seen[condition] = struct{}{}
	}
	return nil
}

func validateWatchConditions(profileID string, tools map[string]bool, conditions []string) error {
	if len(conditions) > 0 && !tools["watch"] {
		return fmt.Errorf("profile %q declares watch_conditions without the watch tool", profileID)
	}
	seen := make(map[string]struct{}, len(conditions))
	for _, condition := range conditions {
		condition = strings.TrimSpace(condition)
		if k, ok := watchkind.Lookup(condition); !ok || !k.Watch {
			return fmt.Errorf("profile %q has unknown watch condition %q", profileID, condition)
		}
		if _, duplicate := seen[condition]; duplicate {
			return fmt.Errorf("profile %q repeats watch condition %q", profileID, condition)
		}
		seen[condition] = struct{}{}
	}
	return nil
}

func resolveProfileScopes(raw toolProfileFile, scopes PathScopeRegistry) (read, write []string, err error) {
	for _, id := range scopeIDList(raw.ReadScope, raw.ReadScopes) {
		r, _, e := ResolveScopeGlobs(scopes, id)
		if e != nil {
			return nil, nil, fmt.Errorf("profile %q read scope %q: %w", raw.ID, id, e)
		}
		read = append(read, r...)
	}
	for _, id := range scopeIDList(raw.WriteScope, raw.WriteScopes) {
		_, w, e := ResolveScopeGlobs(scopes, id)
		if e != nil {
			return nil, nil, fmt.Errorf("profile %q write scope %q: %w", raw.ID, id, e)
		}
		write = append(write, w...)
	}
	return read, write, nil
}

func scopeIDList(primary string, extra []string) []string {
	if primary == "" && len(extra) == 0 {
		return nil
	}
	ids := make([]string, 0, 1+len(extra))
	if primary != "" {
		ids = append(ids, primary)
	}
	ids = append(ids, extra...)
	return ids
}
