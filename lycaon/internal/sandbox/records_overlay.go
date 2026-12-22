package sandbox

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// RecordsOverlay is a profile or project overlay that may only narrow records
// and record_writes, or deny retired tools whose denial translates once at load
// into a narrowing of record_writes.
type RecordsOverlay struct {
	Records      []recordrelations.Kind `yaml:"records,omitempty"`
	RecordWrites []recordrelations.Kind `yaml:"record_writes,omitempty"`
	DenyTools    []string               `yaml:"deny_tools,omitempty"`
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

// TranslateRetiredToolDenials derives record_writes narrowing purely from typed
// retirement metadata (schemas/agent-public-retirements.json via lookup) joined
// to the successor declaration (recordrelations catalog or native tool contract
// owner -> recordrelations kind). Read-only successors and non-retired tools
// narrow nothing.
func TranslateRetiredToolDenials(
	deniedTools []string,
	lookup func(string) (toolcontract.Retirement, bool),
) []recordrelations.Kind {
	if len(deniedTools) == 0 {
		return nil
	}
	if lookup == nil {
		lookup = toolcontract.Retired
	}
	ownerKinds := map[string][]recordrelations.Kind{}
	for _, rel := range recordrelations.All() {
		if !slices.Contains(ownerKinds[rel.Owner], rel.Kind) {
			ownerKinds[rel.Owner] = append(ownerKinds[rel.Owner], rel.Kind)
		}
	}

	seen := map[recordrelations.Kind]bool{}
	var out []recordrelations.Kind
	addKind := func(k recordrelations.Kind) {
		if recordrelations.ValidKind(k) && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, raw := range deniedTools {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		ret, retired := lookup(name)
		if !retired {
			continue
		}
		for _, succ := range ret.Successors {
			// Direct relation successor.
			if rel, ok := recordrelations.Lookup(succ); ok && rel.Write != nil {
				addKind(rel.Kind)
				continue
			}
			// General shell command is not a record-kind narrowing by itself.
			if succ == "command" {
				continue
			}
			// Live tool successor: join non-read-only tool owner to its record kind(s).
			contract, ok := toolcontract.Lookup(succ)
			if !ok || contract.Lifecycle == toolcontract.LifecycleReadOnly {
				continue
			}
			for _, k := range ownerKinds[contract.Owner] {
				addKind(k)
			}
		}
	}
	slices.Sort(out)
	return out
}

// NarrowProfileRecords applies overlay to base, enforcing that overlays only
// narrow records and record_writes and never add a kind outside base. Retired
// tool denials in overlay.DenyTools are translated once at load via
// schemas/agent-public-retirements.json.
func NarrowProfileRecords(base ToolProfile, overlay RecordsOverlay) (ToolProfile, error) {
	return NarrowProfileRecordsWithRetirements(base, overlay, toolcontract.Retired)
}

// NarrowProfileRecordsWithRetirements applies overlay to base using the
// supplied retirement lookup, preserving explicit empty slices distinctly from
// omitted (nil) defaults.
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

	narrowed := TranslateRetiredToolDenials(overlay.DenyTools, lookup)
	if len(narrowed) > 0 {
		writeChanged = true
		for _, k := range narrowed {
			delete(nextWrite, k)
		}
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
	if len(overlay.DenyTools) > 0 {
		out.DenyTools = append(slices.Clone(base.DenyTools), overlay.DenyTools...)
	}
	return out, nil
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
