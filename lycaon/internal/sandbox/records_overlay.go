package sandbox

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// OverlayTranslationReason classifies why a released selector could not be
// translated into typed record-write permission successor operations at load.
type OverlayTranslationReason string

const (
	OverlayErrMissingSuccessor   OverlayTranslationReason = "missing_permission_successor"
	OverlayErrAmbiguousSuccessor OverlayTranslationReason = "ambiguous_permission_successor"
	OverlayErrUnknownSelector    OverlayTranslationReason = "unknown_selector"
)

// OverlayTranslationError is a typed diagnostic returned at load when a
// released selector matches a tool with a missing or ambiguous permission
// successor mapping, or names an unknown tool selector.
type OverlayTranslationError struct {
	Selector    string
	MatchedTool string
	Reason      OverlayTranslationReason
	Detail      string
}

func (e *OverlayTranslationError) Error() string {
	if e.MatchedTool != "" && e.Detail != "" {
		return fmt.Sprintf("records overlay selector %q (matched %q): %s: %s", e.Selector, e.MatchedTool, e.Reason, e.Detail)
	}
	if e.Detail != "" {
		return fmt.Sprintf("records overlay selector %q: %s: %s", e.Selector, e.Reason, e.Detail)
	}
	return fmt.Sprintf("records overlay selector %q: %s", e.Selector, e.Reason)
}

// RecordsOverlay is a profile or project overlay that may only narrow records,
// record_writes, and record_write_operations, or deny released tools whose
// selectors translate once at load into validated catalog operation IDs.
type RecordsOverlay struct {
	Records                   []recordrelations.Kind `yaml:"records,omitempty"`
	RecordWrites              []recordrelations.Kind `yaml:"record_writes,omitempty"`
	RecordWriteOperations     []string               `yaml:"record_write_operations,omitempty"`
	DenyRecordWriteOperations []string               `yaml:"deny_record_write_operations,omitempty"`
	DenyTools                 []string               `yaml:"deny_tools,omitempty"`
}

// ParseRecordsOverlay decodes a records overlay YAML document and checks that
// every named record kind is valid and unique.
func ParseRecordsOverlay(data []byte) (RecordsOverlay, error) {
	var ov RecordsOverlay
	if err := config.DecodeYAML(data, &ov); err != nil {
		return RecordsOverlay{}, fmt.Errorf("records overlay: %w", err)
	}
	if err := validateOverlayKinds("records", ov.Records); err != nil {
		return RecordsOverlay{}, err
	}
	if err := validateOverlayKinds("record_writes", ov.RecordWrites); err != nil {
		return RecordsOverlay{}, err
	}
	return ov, nil
}

func validateOverlayKinds(field string, kinds []recordrelations.Kind) error {
	seen := map[recordrelations.Kind]bool{}
	for _, k := range kinds {
		if !recordrelations.ValidKind(k) {
			return fmt.Errorf("records overlay: unknown %s kind %q", field, k)
		}
		if seen[k] {
			return fmt.Errorf("records overlay: repeated %s kind %q", field, k)
		}
		seen[k] = true
	}
	return nil
}

// TranslateReleasedSelectors expands each released selector (including globs
// such as handoff_* and state_*) strictly against the frozen v1.0.2 tool
// inventory + retired declarations using matchToolPattern, then joins matches
// to validated catalog operation IDs (relations). Live/preview tools outside
// v1.0.2 never alter released wildcard expansion. Missing, ambiguous, or
// unknown mappings fail closed with *OverlayTranslationError.
func TranslateReleasedSelectors(
	selectors []string,
	inventory []string,
	relations []recordrelations.Relation,
	retiredLookup func(string) (toolcontract.Retirement, bool),
) ([]string, error) {
	if len(selectors) == 0 {
		return nil, nil
	}
	if len(inventory) == 0 {
		inventory = toolcontract.ReleasedV102ToolInventory()
	}
	if relations == nil {
		relations = recordrelations.All()
	}
	if retiredLookup == nil {
		retiredLookup = toolcontract.Retired
	}
	validOps, toolToOps := recordrelations.CatalogWriteOperations(relations)

	seen := map[string]bool{}
	var out []string
	addOp := func(op string) {
		op = strings.TrimSpace(op)
		if op != "" && !seen[op] {
			seen[op] = true
			out = append(out, op)
		}
	}

	for _, rawSel := range selectors {
		sel := strings.TrimSpace(rawSel)
		if sel == "" {
			continue
		}
		// MCP dynamic prefix denials are preserved as live tool denials.
		if strings.HasPrefix(sel, "mcp_") {
			continue
		}

		// Expand selector strictly against the frozen v1.0.2 inventory + retirements.
		var matches []string
		for _, toolName := range inventory {
			if matchToolPattern(sel, toolName) {
				matches = append(matches, toolName)
			}
		}
		if len(matches) == 0 {
			if !strings.Contains(sel, "*") {
				if _, ok := retiredLookup(sel); ok {
					matches = []string{sel}
				} else if _, ok := toolcontract.Lookup(sel); ok {
					// Unrelated live tool denial (post-v1.0.2 live tool): preserve in DenyTools.
					if ops := toolToOps[sel]; len(ops) > 0 {
						for _, op := range ops {
							addOp(op)
						}
					}
					continue
				} else {
					return nil, &OverlayTranslationError{
						Selector: sel,
						Reason:   OverlayErrUnknownSelector,
						Detail:   "selector matches no v1.0.2 released tool, retired tool, or live tool contract",
					}
				}
			} else {
				return nil, &OverlayTranslationError{
					Selector: sel,
					Reason:   OverlayErrUnknownSelector,
					Detail:   "wildcard selector matches no tool in the v1.0.2 released inventory",
				}
			}
		}

		for _, matched := range matches {
			if ops := toolToOps[matched]; len(ops) > 0 {
				for _, op := range ops {
					addOp(op)
				}
				continue
			}
			ret, retired := retiredLookup(matched)
			if !retired {
				// Proven v1.0.2 live tool not retired to a catalog operation:
				// preserved as a live denial in DenyTools.
				continue
			}
			if len(ret.PermissionOperations) > 0 {
				for _, op := range ret.PermissionOperations {
					if !validOps[op] {
						return nil, &OverlayTranslationError{
							Selector:    sel,
							MatchedTool: matched,
							Reason:      OverlayErrMissingSuccessor,
							Detail:      fmt.Sprintf("declared permission operation %q is not in the validated relation catalog", op),
						}
					}
					addOp(op)
				}
				continue
			}
			if ret.ContentContract != "" {
				continue
			}
			if len(ret.Successors) == 0 {
				return nil, &OverlayTranslationError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      OverlayErrMissingSuccessor,
					Detail:      "retired tool declares neither successors nor typed permission_operations",
				}
			}
			for _, succ := range ret.Successors {
				if ops := toolToOps[succ]; len(ops) > 0 {
					for _, op := range ops {
						addOp(op)
					}
					continue
				}
				if succ == "command" {
					if _, isCmdForm := toolcontract.RetiredCommandForms(matched); isCmdForm {
						continue
					}
					return nil, &OverlayTranslationError{
						Selector:    sel,
						MatchedTool: matched,
						Reason:      OverlayErrMissingSuccessor,
						Detail:      "public successor \"command\" alone conveys no record-write permission mapping; declare typed permission_operations",
					}
				}
				if _, isLive := toolcontract.Lookup(succ); isLive {
					// Live successor not yet retired to a catalog operation: preserved as live denial.
					continue
				}
				return nil, &OverlayTranslationError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      OverlayErrMissingSuccessor,
					Detail:      fmt.Sprintf("successor %q has no validated catalog operation or live tool contract", succ),
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// NarrowProfileRecords applies overlay to base using the compiled relation
// catalog and retired tool registry, enforcing that overlays only narrow
// records, record_writes, and operation permissions and never widen authority.
func NarrowProfileRecords(base ToolProfile, overlay RecordsOverlay) (ToolProfile, error) {
	return NarrowProfileRecordsWithCatalog(base, overlay, nil, nil, toolcontract.Retired)
}

// NarrowProfileRecordsWithCatalog applies overlay to base using the supplied
// released tool inventory, relation catalog, and retirement lookup, preserving
// explicit empty slices distinctly from omitted (nil) grants.
func NarrowProfileRecordsWithCatalog(
	base ToolProfile,
	overlay RecordsOverlay,
	inventory []string,
	relations []recordrelations.Relation,
	lookup func(string) (toolcontract.Retirement, bool),
) (ToolProfile, error) {
	if relations == nil {
		relations = recordrelations.All()
	}
	validOps, _ := recordrelations.CatalogWriteOperations(relations)

	for _, op := range overlay.RecordWriteOperations {
		if !validOps[op] {
			return ToolProfile{}, fmt.Errorf("records overlay: unknown write operation %q", op)
		}
	}
	for _, op := range overlay.DenyRecordWriteOperations {
		if !validOps[op] {
			return ToolProfile{}, fmt.Errorf("records overlay: unknown denied write operation %q", op)
		}
	}

	baseRead := profileKinds(base)
	baseWrite := profileWriteKinds(base, baseRead)

	nextRead := make(map[recordrelations.Kind]bool, len(baseRead))
	for k := range baseRead {
		nextRead[k] = true
	}
	readChanged := false
	if overlay.Records != nil {
		readChanged = true
		allowed := make(map[recordrelations.Kind]bool, len(overlay.Records))
		for _, k := range overlay.Records {
			if !baseRead[k] {
				return ToolProfile{}, fmt.Errorf("records overlay cannot add read kind %q to profile %q", k, base.ID)
			}
			allowed[k] = true
		}
		nextRead = allowed
	}

	nextWrite := make(map[recordrelations.Kind]bool, len(baseWrite))
	for k := range baseWrite {
		if nextRead[k] {
			nextWrite[k] = true
		}
	}
	writeChanged := readChanged
	if overlay.RecordWrites != nil {
		writeChanged = true
		allowed := make(map[recordrelations.Kind]bool, len(overlay.RecordWrites))
		for _, k := range overlay.RecordWrites {
			if !baseWrite[k] {
				return ToolProfile{}, fmt.Errorf("records overlay cannot add write kind %q to profile %q", k, base.ID)
			}
			if !nextRead[k] {
				return ToolProfile{}, fmt.Errorf("records overlay write kind %q is outside effective records on profile %q", k, base.ID)
			}
			allowed[k] = true
		}
		nextWrite = allowed
	}

	nextOps := slices.Clone(base.RecordWriteOperations)
	if overlay.RecordWriteOperations != nil {
		if base.RecordWriteOperations != nil {
			for _, op := range overlay.RecordWriteOperations {
				if !slices.Contains(base.RecordWriteOperations, op) {
					return ToolProfile{}, fmt.Errorf("records overlay cannot add write operation %q to profile %q", op, base.ID)
				}
			}
		}
		nextOps = slices.Clone(overlay.RecordWriteOperations)
		sort.Strings(nextOps)
	}

	translatedDeniedOps, err := TranslateReleasedSelectors(overlay.DenyTools, inventory, relations, lookup)
	if err != nil {
		return ToolProfile{}, err
	}
	nextDeniedOps := mergeUniqueSorted(base.DenyRecordWriteOperations, overlay.DenyRecordWriteOperations, translatedDeniedOps)

	// Intersect explicit allowlist with newly denied operations.
	if nextOps != nil && len(nextDeniedOps) > 0 {
		filtered := make([]string, 0, len(nextOps))
		for _, op := range nextOps {
			if !slices.Contains(nextDeniedOps, op) {
				filtered = append(filtered, op)
			}
		}
		nextOps = filtered
	}

	out := base
	if readChanged {
		out.Records = sortedKinds(nextRead)
	} else {
		out.Records = slices.Clone(base.Records)
	}
	if writeChanged {
		out.RecordWrites = sortedKinds(nextWrite)
	} else {
		out.RecordWrites = slices.Clone(base.RecordWrites)
	}
	out.RecordWriteOperations = nextOps
	out.DenyRecordWriteOperations = nextDeniedOps
	if len(overlay.DenyTools) > 0 {
		out.DenyTools = append(slices.Clone(base.DenyTools), overlay.DenyTools...)
	}
	return out, nil
}

func mergeUniqueSorted(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, s := range list {
			s = strings.TrimSpace(s)
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func sortedKinds(set map[recordrelations.Kind]bool) []recordrelations.Kind {
	// Always return a non-nil slice so explicit empty ([]Kind{}) is preserved
	// distinctly from omitted (nil).
	out := make([]recordrelations.Kind, 0, len(set))
	for _, k := range recordrelations.Kinds {
		if set[k] {
			out = append(out, k)
		}
	}
	return out
}
