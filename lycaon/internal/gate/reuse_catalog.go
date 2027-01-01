package gate

import (
	"bytes"
	_ "embed"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/pkg/api"
)

// Cited fact keys whose values decisions read.
const (
	FactBoundaryEgress         = "boundary.egress"
	FactBoundaryExecution      = "boundary.execution"
	FactUnheldPathRule         = "boundary.unheld_path_rule"
	FactSecretIssuerUnverified = "secret.issuer_unverified"
	FactCommandStartedBy       = "command.started_by"
	FactRuleLayer              = "rule.layer"
)

// Values of FactRuleLayer.
const (
	RuleLayerPerson  = "person"
	RuleLayerProject = "project"
)

// Quiet is what a quiet answer to a reason keys on.
type Quiet string

const (
	// QuietReason quiets the reason class.
	QuietReason Quiet = "reason"
	// QuietExactAction quiets only the byte-identical action.
	QuietExactAction Quiet = "exact_action"
	// QuietNone offers no quiet.
	QuietNone Quiet = "none"
)

//go:embed reuse.yaml
var reuseYAML []byte

type reuseEntry struct {
	reuse Reuse
	quiet Quiet
}

type reuseDecls struct {
	gates map[api.ApprovalGate]reuseEntry
	facts map[string]reuseEntry
}

var reuseCatalog = mustLoadReuseCatalog(reuseYAML)

func mustLoadReuseCatalog(raw []byte) reuseDecls {
	out, err := loadReuseCatalog(raw)
	if err != nil {
		panic(err)
	}
	return out
}

type reuseEntryYAML struct {
	Shape string `yaml:"shape"`
	Scope string `yaml:"scope"`
	Quiet string `yaml:"quiet"`
}

// loadReuseCatalog parses the reuse declarations, refusing unknown gates,
// fact keys, shapes, scopes, and quiet keys, and requiring every gate.
func loadReuseCatalog(raw []byte) (reuseDecls, error) {
	var doc struct {
		Gates map[string]reuseEntryYAML `yaml:"gates"`
		Facts map[string]reuseEntryYAML `yaml:"facts"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		return reuseDecls{}, fmt.Errorf("gate reuse catalog: %w", err)
	}
	out := reuseDecls{gates: map[api.ApprovalGate]reuseEntry{}, facts: map[string]reuseEntry{}}
	known := map[api.ApprovalGate]bool{}
	for _, g := range api.AllApprovalGateValues() {
		known[g] = true
	}
	for id, row := range doc.Gates {
		g := api.ApprovalGate(id)
		if !known[g] {
			return reuseDecls{}, fmt.Errorf("gate reuse catalog: unknown gate %q", id)
		}
		entry, err := parseReuseEntry(row)
		if err != nil {
			return reuseDecls{}, fmt.Errorf("gate reuse catalog: gate %s: %w", id, err)
		}
		out.gates[g] = entry
	}
	for g := range known {
		if _, ok := out.gates[g]; !ok {
			return reuseDecls{}, fmt.Errorf("gate reuse catalog: gate %s undeclared", g)
		}
	}
	for key, row := range doc.Facts {
		switch key {
		case FactBoundaryEgress, FactBoundaryExecution, FactSecretIssuerUnverified:
		default:
			return reuseDecls{}, fmt.Errorf("gate reuse catalog: unknown fact %q", key)
		}
		entry, err := parseReuseEntry(row)
		if err != nil {
			return reuseDecls{}, fmt.Errorf("gate reuse catalog: fact %s: %w", key, err)
		}
		out.facts[key] = entry
	}
	return out, nil
}

func parseReuseEntry(row reuseEntryYAML) (reuseEntry, error) {
	var entry reuseEntry
	switch ReuseShape(row.Shape) {
	case ReuseExactAction, ReusePredicate:
		entry.reuse.Shape = ReuseShape(row.Shape)
		switch Scope(row.Scope) {
		case ScopeChat, ScopeProject, ScopeDevice:
			entry.reuse.Scope = Scope(row.Scope)
		default:
			return reuseEntry{}, fmt.Errorf("unknown scope %q", row.Scope)
		}
	case "none":
		if row.Scope != "" {
			return reuseEntry{}, fmt.Errorf("shape none takes no scope")
		}
	default:
		return reuseEntry{}, fmt.Errorf("unknown shape %q", row.Shape)
	}
	switch q := Quiet(row.Quiet); q {
	case QuietReason, QuietExactAction, QuietNone:
		entry.quiet = q
	default:
		return reuseEntry{}, fmt.Errorf("unknown quiet %q", row.Quiet)
	}
	return entry, nil
}
