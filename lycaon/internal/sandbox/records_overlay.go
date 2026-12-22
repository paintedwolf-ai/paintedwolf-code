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
)

// OverlayTranslationError is a typed diagnostic returned at load when a
// released selector matches a tool with a missing or ambiguous permission
// successor mapping.
type OverlayTranslationError struct {
	Selector    string
	MatchedTool string
	Reason      OverlayTranslationReason
	Detail      string
}

func (e *OverlayTranslationError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("records overlay selector %q (matched %q): %s: %s", e.Selector, e.MatchedTool, e.Reason, e.Detail)
	}
	return fmt.Sprintf("records overlay selector %q (matched %q): %s", e.Selector, e.MatchedTool, e.Reason)
}

// RecordsOverlay is a profile or project overlay that may only narrow records,
// record_writes, and record_write_operations, or deny released tools whose
// selectors translate once at load into denied catalog operation IDs.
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
// such as handoff_* and state_*) with the released selector engine
// (matchToolPattern) against the shipped tool inventory, then maps each match
// through typed permission successor operations in the retirement registry.
// The public successor "command" alone conveys no record-write authority.
// Ambiguous or missing mappings fail closed with *OverlayTranslationError.
func TranslateReleasedSelectors(
	selectors []string,
	inventory []string,
	retiredLookup func(string) (toolcontract.Retirement, bool),
	permOpsLookup func(string) ([]string, bool),
) ([]string, error) {
	if len(selectors) == 0 {
		return nil, nil
	}
	if len(inventory) == 0 {
		inventory = toolcontract.ShippedToolInventory()
	}
	if retiredLookup == nil {
		retiredLookup = toolcontract.Retired
	}
	if permOpsLookup == nil {
		permOpsLookup = toolcontract.PermissionSuccessorOperations
	}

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
		// Expand selector with the released selector engine against the shipped inventory.
		var matches []string
		for _, toolName := range inventory {
			if matchToolPattern(sel, toolName) {
				matches = append(matches, toolName)
			}
		}
		// Also check exact retired lookup in case a custom test registry provides a
		// retired tool outside the default shipped inventory.
		if len(matches) == 0 && !strings.Contains(sel, "*") {
			if _, ok := retiredLookup(sel); ok {
				matches = []string{sel}
			} else if _, ok := permOpsLookup(sel); ok {
				matches = []string{sel}
			}
		}

		for _, matched := range matches {
			if ops, ok := permOpsLookup(matched); ok {
				for _, op := range ops {
					addOp(op)
				}
				continue
			}
			ret, retired := retiredLookup(matched)
			if !retired {
				// Live non-record tool (e.g. secret_*, web_search, mcp_*): no record-write op.
				continue
			}
			if len(ret.PermissionOperations) > 0 {
				for _, op := range ret.PermissionOperations {
					addOp(op)
				}
				continue
			}
			if ret.ContentContract != "" {
				// Non-callable content contract narrows no write operation.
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
				if ops, ok := permOpsLookup(succ); ok {
					for _, op := range ops {
						addOp(op)
					}
					continue
				}
				if succ == "command" {
					// Public successor "command" alone conveys no record-write authority.
					// Known non-record command forms (read, write, git_*, etc.) narrow nothing;
					// any other retired tool with only "command" and no permission_operations
					// fails closed with a typed diagnostic.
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
				if c, ok := toolcontract.Lookup(succ); ok && c.Lifecycle == toolcontract.LifecycleReadOnly {
					continue
				}
				return nil, &OverlayTranslationError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      OverlayErrMissingSuccessor,
					Detail:      fmt.Sprintf("successor %q has no typed record-write permission mapping", succ),
				}
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// NarrowProfileRecords applies overlay to base, enforcing that overlays only
// narrow records, record_writes, and operation permissions and never widen
// authority. Released tool selectors in overlay.DenyTools are expanded and
// translated once at load.
func NarrowProfileRecords(base ToolProfile, overlay RecordsOverlay) (ToolProfile, error) {
	return NarrowProfileRecordsWithRetirements(base, overlay, toolcontract.Retired)
}

// NarrowProfileRecordsWithRetirements applies overlay to base using the
// supplied retirement lookup, preserving explicit empty slices distinctly from
// omitted (nil) grants.
func NarrowProfileRecordsWithRetirements(
	base ToolProfile,
	overlay RecordsOverlay,
	lookup func(string) (toolcontract.Retirement, bool),
) (ToolProfile, error) {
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

	translatedDeniedOps, err := TranslateReleasedSelectors(overlay.DenyTools, nil, lookup, nil)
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
