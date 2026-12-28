package invariants

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// EvidenceDirEnv enables structured invariant evidence emission when set to a directory path.
const EvidenceDirEnv = "PW_INVARIANT_EVIDENCE_DIR"

// SuiteEvidence records live registered families, per-rule evaluation outcomes,
// and fixture-enrollment contract status without raw fixture data.
type SuiteEvidence struct {
	SchemaVersion              int               `json:"schema_version"`
	Suite                      string            `json:"suite"`
	Package                    string            `json:"package"`
	Revision                   string            `json:"revision,omitempty"`
	Selection                  string            `json:"selection,omitempty"`
	Shard                      string            `json:"shard,omitempty"`
	Producer                   string            `json:"producer,omitempty"`
	Filtered                   bool              `json:"filtered"`
	ActiveFilters              map[string]string `json:"active_filters,omitempty"`
	ExitCode                   int               `json:"exit_code"`
	SnibtestEnrollmentEnforced bool              `json:"snibtest_enrollment_enforced"`
	FixtureEvidenceGranularity string            `json:"fixture_evidence_granularity"`
	FixtureEvidenceStatus      string            `json:"fixture_evidence_status"`
	Families                   []FamilyEvidence  `json:"families"`
}

// FamilyEvidence records one registered invariant family's rules and outcomes.
type FamilyEvidence struct {
	Name       string         `json:"name"`
	NeedsTypes bool           `json:"needs_types"`
	Rules      []RuleEvidence `json:"rules"`
}

// RuleEvidence records one registered rule's evaluation counts and exemption keys.
type RuleEvidence struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Evaluated           bool     `json:"evaluated"`
	Outcome             string   `json:"outcome"`
	ViolationCount      int      `json:"violation_count"`
	MissingAnchorCount  int      `json:"missing_anchor_count"`
	StaleExemptionCount int      `json:"stale_exemption_count"`
	ExemptionCount      int      `json:"exemption_count"`
	ExemptionKeys       []string `json:"exemption_keys,omitempty"`
}

// EvidenceRecorder captures evaluation results against live registered families.
type EvidenceRecorder struct {
	mu       sync.Mutex
	suite    SuiteEvidence
	ruleRefs map[string]*RuleEvidence
}

// NewEvidenceRecorder derives expected family and rule identities directly from live registration.
// Partial-run flags are inspected later in WriteIfEnabled after m.Run() parses flags.
func NewEvidenceRecorder(suite, pkg string, families ...Family) *EvidenceRecorder {
	revision := strings.TrimSpace(os.Getenv("PW_INVARIANT_EVIDENCE_REVISION"))
	if revision == "" {
		revision = strings.TrimSpace(os.Getenv("GITHUB_SHA"))
	}
	rec := &EvidenceRecorder{
		suite: SuiteEvidence{
			SchemaVersion: 1,
			Suite:         suite,
			Package:       pkg,
			Revision:      revision,
			Selection:     strings.TrimSpace(os.Getenv("PW_INVARIANT_EVIDENCE_SELECTION")),
			Shard:         strings.TrimSpace(os.Getenv("PW_GO_SHARD")),
			Producer:      fmt.Sprintf("pid-%d", os.Getpid()),
			Families:      make([]FamilyEvidence, 0, len(families)),
		},
		ruleRefs: make(map[string]*RuleEvidence),
	}
	for _, fam := range families {
		fe := FamilyEvidence{
			Name:       fam.Name,
			NeedsTypes: fam.NeedsTypes,
			Rules:      make([]RuleEvidence, 0, len(fam.Invariants)),
		}
		for _, rule := range fam.Invariants {
			keys := make([]string, 0, len(rule.Exempt))
			for _, ex := range rule.Exempt {
				keys = append(keys, ex.Key)
			}
			slices.Sort(keys)
			fe.Rules = append(fe.Rules, RuleEvidence{
				ID:             fam.Name + "/" + rule.Name,
				Name:           rule.Name,
				Evaluated:      false,
				Outcome:        "not_evaluated",
				ExemptionCount: len(rule.Exempt),
				ExemptionKeys:  keys,
			})
		}
		rec.suite.Families = append(rec.suite.Families, fe)
	}
	for fi := range rec.suite.Families {
		fam := &rec.suite.Families[fi]
		for ri := range fam.Rules {
			rule := &fam.Rules[ri]
			rec.ruleRefs[rule.ID] = rule
		}
	}
	return rec
}

// RecordResult stores structured counts from one snib.Result without raw fixture text.
func (r *EvidenceRecorder) RecordResult(familyName, ruleName string, res Result) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	id := familyName + "/" + ruleName
	entry, ok := r.ruleRefs[id]
	if !ok {
		return
	}
	entry.Evaluated = true
	entry.ViolationCount = len(res.Violations)
	entry.MissingAnchorCount = len(res.MissingAnchors)
	entry.StaleExemptionCount = len(res.StaleExemptions)
	switch {
	case res.Err != nil:
		entry.Outcome = "error"
	case res.Failed():
		entry.Outcome = "violated"
	default:
		entry.Outcome = "passed"
	}
}

// activeTestFilters mirrors snibtest.Run's partial-run flag checks after flag.Parse().
func activeTestFilters() map[string]string {
	filters := map[string]string{}
	for _, name := range []string{"test.run", "test.skip", "test.list", "test.fuzz"} {
		if f := flag.Lookup(name); f != nil {
			if val := strings.TrimSpace(f.Value.String()); val != "" {
				filters[name] = val
			}
		}
	}
	if len(filters) == 0 {
		return nil
	}
	return filters
}

// WriteIfEnabled atomically writes the suite evidence JSON when PW_INVARIANT_EVIDENCE_DIR is set.
// Call after m.Run() and final suite checks so parsed flags and final exit code are accurate.
func (r *EvidenceRecorder) WriteIfEnabled(exitCode int, snibtestEnrollmentEnforced bool) error {
	if r == nil {
		return nil
	}
	dir := strings.TrimSpace(os.Getenv(EvidenceDirEnv))
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create invariant evidence dir: %w", err)
	}
	filters := activeTestFilters()
	r.mu.Lock()
	r.suite.ActiveFilters = filters
	r.suite.Filtered = len(filters) > 0
	r.suite.ExitCode = exitCode
	r.suite.SnibtestEnrollmentEnforced = snibtestEnrollmentEnforced

	allEvaluated := len(r.ruleRefs) > 0
	for _, entry := range r.ruleRefs {
		if !entry.Evaluated {
			allEvaluated = false
			break
		}
	}

	if snibtestEnrollmentEnforced {
		r.suite.FixtureEvidenceGranularity = "rule"
		switch {
		case r.suite.Filtered:
			r.suite.FixtureEvidenceStatus = "partial"
		case exitCode == 0 && allEvaluated:
			r.suite.FixtureEvidenceStatus = "verified"
		default:
			// A nonzero exit code alone does not isolate missing fixture enrollment
			// from repository rule violations or other test failures.
			r.suite.FixtureEvidenceStatus = "unknown"
		}
	} else {
		r.suite.FixtureEvidenceGranularity = "none"
		r.suite.FixtureEvidenceStatus = "unknown"
	}
	payload, err := json.MarshalIndent(r.suite, "", "  ")
	r.mu.Unlock()
	if err != nil {
		return fmt.Errorf("marshal invariant evidence: %w", err)
	}
	payload = append(payload, '\n')

	shardTag := "unsharded"
	if r.suite.Shard != "" {
		shardTag = strings.NewReplacer("/", "-", " ", "_").Replace(r.suite.Shard)
	}
	name := fmt.Sprintf("%s-%s-%d", r.suite.Suite, shardTag, os.Getpid())
	target := filepath.Join(dir, name+".json")
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.tmp", name))
	if err := os.WriteFile(tmp, payload, 0o644); err != nil {
		return fmt.Errorf("write temp invariant evidence: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename invariant evidence: %w", err)
	}
	return nil
}
