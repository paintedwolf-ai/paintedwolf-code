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

// retiredWriteToolKind maps released tools that wrote coordination or session
// state to the record kind whose writes their denial narrows when the tool is
// recorded as retired in schemas/agent-public-retirements.json.
var retiredWriteToolKind = map[string]recordrelations.Kind{
	// Coordination write tools (retired in v1.0.2 or retiring to coordination rows)
	"delegate_dispatch":     recordrelations.CoordinationKind,
	"handoff_init":          recordrelations.CoordinationKind,
	"request_budget":        recordrelations.CoordinationKind,
	"extend_worker_budget":  recordrelations.CoordinationKind,
	"decline_worker_budget": recordrelations.CoordinationKind,
	"task":                  recordrelations.CoordinationKind,
	"worker_cancel":         recordrelations.CoordinationKind,
	"complete_leg":          recordrelations.CoordinationKind,
	"handoff_reserve":       recordrelations.CoordinationKind,
	"handoff_release":       recordrelations.CoordinationKind,
	"handoff_release_all":   recordrelations.CoordinationKind,
	"request_decision":      recordrelations.CoordinationKind,
	"answer_decision":       recordrelations.CoordinationKind,
	"promote_overlay":       recordrelations.CoordinationKind,
	"reject_overlay":        recordrelations.CoordinationKind,

	// Session write tools (retired in v1.0.2 or retiring to session rows)
	"delegate_init":                recordrelations.SessionKind,
	"delegate_decompose":           recordrelations.SessionKind,
	"parse_decomposition":          recordrelations.SessionKind,
	"parse_delegation_plan":        recordrelations.SessionKind,
	"plan_append_review_evidence":  recordrelations.SessionKind,
	"state_update":                 recordrelations.SessionKind,
	"ask_user":                     recordrelations.SessionKind,
	"fanout_plan":                  recordrelations.SessionKind,
	"workflow_advance":             recordrelations.SessionKind,
	"workflow_transition":          recordrelations.SessionKind,
	"submit_verdict":               recordrelations.SessionKind,
	"workflow_compose":             recordrelations.SessionKind,
	"workflow_compose_from_template": recordrelations.SessionKind,
	"workflow_persist":             recordrelations.SessionKind,
	"state_start":                  recordrelations.SessionKind,
	"held_stop":                    recordrelations.SessionKind,
}

// TranslateRetiredToolDenials translates denied retired tool names (keyed by
// schemas/agent-public-retirements.json via lookup) into record kinds to remove
// from record_writes at load. Only tools actually recorded as retired by lookup
// are translated.
func TranslateRetiredToolDenials(
	deniedTools []string,
	lookup func(string) (toolcontract.Retirement, bool),
) []recordrelations.Kind {
	if len(deniedTools) == 0 || lookup == nil {
		return nil
	}
	seen := map[recordrelations.Kind]bool{}
	var out []recordrelations.Kind
	for _, raw := range deniedTools {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, retired := lookup(name); !retired {
			continue
		}
		kind, ok := retiredWriteToolKind[name]
		if !ok || seen[kind] {
			continue
		}
		seen[kind] = true
		out = append(out, kind)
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
// supplied retirement lookup.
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
	if overlay.Records != nil {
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
	if overlay.RecordWrites != nil {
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

	for _, narrowed := range TranslateRetiredToolDenials(overlay.DenyTools, lookup) {
		delete(nextWrite, narrowed)
	}

	out := base
	out.Records = sortedKinds(nextRead)
	out.RecordWrites = sortedKinds(nextWrite)
	if len(overlay.DenyTools) > 0 {
		out.DenyTools = append(slices.Clone(base.DenyTools), overlay.DenyTools...)
	}
	return out, nil
}

func sortedKinds(set map[recordrelations.Kind]bool) []recordrelations.Kind {
	out := make([]recordrelations.Kind, 0, len(set))
	for _, k := range recordrelations.Kinds {
		if set[k] {
			out = append(out, k)
		}
	}
	return out
}
