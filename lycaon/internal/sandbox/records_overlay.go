package sandbox

import (
	"fmt"
	"maps"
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

// RecordsOverlay is a profile or project overlay. Records and
// RecordWriteOperations list what is left of a profile's own; the denials take
// away. The tools it denies also take away the operations that stand for them.
type RecordsOverlay struct {
	Records                   []recordrelations.Kind `yaml:"records,omitempty"`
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

// TranslateReleasedSelectors returns the record operations that stand for the
// v1.0.2 tools the selectors match. A glob matches the tools of that release
// only, so later tools never widen it.
//
// unknown lists the selectors that name no released tool, no current tool and
// no command. They deny nothing, so whoever wrote one has to be told.
func TranslateReleasedSelectors(
	selectors []string,
	inventory []string,
	relations []recordrelations.Relation,
	retiredLookup func(string) (toolcontract.Retirement, bool),
) (operations, unknown []string, err error) {
	if len(selectors) == 0 {
		return nil, nil, nil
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
	_, toolToOps, err := recordrelations.ResolveReleasedToolOperations(relations, inventory, retiredLookup)
	if err != nil {
		return nil, nil, &OverlayTranslationError{
			Reason: OverlayErrAmbiguousSuccessor,
			Detail: err.Error(),
		}
	}

	seen := map[string]bool{}
	addOp := func(op string) {
		op = strings.TrimSpace(op)
		if op != "" && !seen[op] {
			seen[op] = true
			operations = append(operations, op)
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

		// Expand selector strictly against the frozen released inventory.
		var matches []string
		for _, toolName := range inventory {
			if matchToolPattern(sel, toolName) {
				matches = append(matches, toolName)
			}
		}
		if len(matches) == 0 {
			// A live tool outside v1.0.2 or a command stays a live denial.
			if _, ok := toolcontract.Lookup(sel); !ok && !toolcontract.IsCatalogCommand(sel) {
				unknown = append(unknown, sel)
			}
			continue
		}

		for _, matched := range matches {
			if ops := toolToOps[matched]; len(ops) > 0 {
				for _, op := range ops {
					addOp(op)
				}
				continue
			}
			ret, retired := retiredLookup(matched)
			if !retired || ret.ContentContract != "" {
				continue
			}
			if len(ret.Successors) == 0 {
				return nil, nil, &OverlayTranslationError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      OverlayErrMissingSuccessor,
					Detail:      "retired tool declares neither successors nor typed permission_operations",
				}
			}
			for _, succ := range ret.Successors {
				if succ == "command" {
					if _, isCmdForm := toolcontract.RetiredCommandForms(matched); isCmdForm {
						continue
					}
					return nil, nil, &OverlayTranslationError{
						Selector:    sel,
						MatchedTool: matched,
						Reason:      OverlayErrMissingSuccessor,
						Detail:      "public successor \"command\" alone conveys no record-write permission mapping; declare typed permission_operations",
					}
				}
				if _, isLive := toolcontract.Lookup(succ); isLive {
					continue
				}
				return nil, nil, &OverlayTranslationError{
					Selector:    sel,
					MatchedTool: matched,
					Reason:      OverlayErrMissingSuccessor,
					Detail:      fmt.Sprintf("successor %q has no validated catalog operation or live tool contract", succ),
				}
			}
		}
	}
	sort.Strings(operations)
	return operations, unknown, nil
}

// NarrowProfileRecords applies overlay to base with the compiled relation
// catalog and the retired tools. What the overlay lists and base does not have
// is not added.
func NarrowProfileRecords(base ToolProfile, overlay RecordsOverlay) (ToolProfile, error) {
	return NarrowProfileRecordsWithCatalog(base, overlay, nil, nil, toolcontract.Retired)
}

// NarrowProfileRecordsWithCatalog is NarrowProfileRecords with the supplied
// released tools, relation catalog and retired tools.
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
	validOps, _, err := recordrelations.ResolveReleasedToolOperations(relations, inventory, lookup)
	if err != nil {
		return ToolProfile{}, err
	}
	for _, op := range slices.Concat(overlay.RecordWriteOperations, overlay.DenyRecordWriteOperations) {
		if !validOps[op] {
			return ToolProfile{}, fmt.Errorf("records overlay: unknown write operation %q", op)
		}
	}
	denied, unknown, err := TranslateReleasedSelectors(overlay.DenyTools, inventory, relations, lookup)
	if err != nil {
		return ToolProfile{}, err
	}
	if len(unknown) > 0 {
		return ToolProfile{}, unknownDenial(unknown[0])
	}

	out := base
	out.Records = slices.Clone(base.Records)
	if overlay.Records != nil {
		kinds := profileKinds(base)
		maps.DeleteFunc(kinds, func(k recordrelations.Kind, _ bool) bool { return !slices.Contains(overlay.Records, k) })
		out.Records = sortedKinds(kinds)
	}
	if overlay.RecordWriteOperations != nil {
		for op := range base.writeOperations(relations) {
			if !slices.Contains(overlay.RecordWriteOperations, op) {
				denied = append(denied, op)
			}
		}
	}
	out.RecordWriteOperations = slices.Clone(base.RecordWriteOperations)
	out.DenyRecordWriteOperations = mergeUniqueSorted(base.DenyRecordWriteOperations, overlay.DenyRecordWriteOperations, denied)
	out.DenyTools = slices.Concat(base.DenyTools, overlay.DenyTools)
	return out, nil
}

// WithoutRecordWrites is the profile when nobody can tell what it may write.
func (p ToolProfile) WithoutRecordWrites() ToolProfile {
	p.DenyRecordWriteOperations = mergeUniqueSorted(p.DenyRecordWriteOperations, slices.Collect(maps.Keys(p.WriteOperations())))
	return p
}

func unknownDenial(selector string) error {
	return &OverlayTranslationError{
		Selector: selector,
		Reason:   OverlayErrUnknownSelector,
		Detail:   "selector names no tool of v1.0.2, no current tool and no command",
	}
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
	for _, k := range recordrelations.Kinds() {
		if set[k] {
			out = append(out, k)
		}
	}
	return out
}
