package modelinfo

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

// DeclaredModelIDNamespaces returns the non-empty namespace forms supported
// by the provider kind catalog.
func DeclaredModelIDNamespaces() []providerkind.ModelIDNamespace {
	return []providerkind.ModelIDNamespace{
		providerkind.ModelIDNamespaceFireworksAccount,
		providerkind.ModelIDNamespaceCloudflareScoped,
		providerkind.ModelIDNamespaceVendorSlash,
		providerkind.ModelIDNamespaceBedrockProfile,
	}
}

// CatalogSnapshot is one validated, immutable generation of model lookup tables
// (namespaces, thinking rules, and cutoff rules) published atomically together
// so correlated reads never observe mixed generations.
type CatalogSnapshot struct {
	namespacesExplicit bool
	namespaces         []providerkind.ModelIDNamespace
	thinking           []ThinkingRule
	cutoffs            []CutoffRule
}

// ActiveNamespaces returns a defensive copy of this snapshot's active namespaces.
func (s *CatalogSnapshot) ActiveNamespaces() []providerkind.ModelIDNamespace {
	if s != nil && s.namespacesExplicit {
		return slices.Clone(s.namespaces)
	}
	return DeclaredModelIDNamespaces()
}

// MatchThinkingRule resolves model against this snapshot's thinking rules using
// this snapshot's namespace set.
func (s *CatalogSnapshot) MatchThinkingRule(model string) (ThinkingRule, bool) {
	if s == nil {
		return ThinkingRule{}, false
	}
	return matchModelRuleWithNamespaces(s.ActiveNamespaces(), model, s.thinking, func(r ThinkingRule) (ModelIDRuleSpec, bool) {
		return r.ModelIDs(), true
	})
}

// MatchThinkingRuleFor resolves model against this snapshot's thinking rules
// under a known provider namespace.
func (s *CatalogSnapshot) MatchThinkingRuleFor(ns providerkind.ModelIDNamespace, model string) (ThinkingRule, bool) {
	if s == nil {
		return ThinkingRule{}, false
	}
	return MatchThinkingRuleInFor(ns, model, s.thinking)
}

// ResolveContinuationPolicyFor resolves the continuation policy against this
// snapshot under a known provider namespace.
func (s *CatalogSnapshot) ResolveContinuationPolicyFor(ns providerkind.ModelIDNamespace, model string) ContinuationPolicy {
	if rule, ok := s.MatchThinkingRuleFor(ns, model); ok {
		if policy, ok := ParseContinuationPolicy(rule.ContinuationPolicy); ok {
			return policy
		}
	}
	return ContinuationPolicyDefault
}

var (
	catalogWriteMu sync.Mutex
	activeCatalog  atomic.Pointer[CatalogSnapshot]
)

func cloneNamespaces(namespaces []providerkind.ModelIDNamespace) (explicit bool, unique []providerkind.ModelIDNamespace) {
	if namespaces == nil {
		return false, nil
	}
	unique = make([]providerkind.ModelIDNamespace, 0, len(namespaces))
	for _, ns := range namespaces {
		if ns == providerkind.ModelIDNamespaceNone || slices.Contains(unique, ns) {
			continue
		}
		unique = append(unique, ns)
	}
	return true, unique
}

func cloneThinkingRules(rules []ThinkingRule) []ThinkingRule {
	if len(rules) == 0 {
		return nil
	}
	own := append([]ThinkingRule(nil), rules...)
	for i := range own {
		own[i].Models = append([]string(nil), own[i].Models...)
		own[i].Prefixes = append([]string(nil), own[i].Prefixes...)
		own[i].LegacyMatch = slices.Clone(own[i].LegacyMatch)
		own[i].Controls = own[i].Controls.Clone()
	}
	return own
}

// NewCatalogSnapshot constructs an immutable generation of model lookup tables.
func NewCatalogSnapshot(
	namespaces []providerkind.ModelIDNamespace,
	thinking []ThinkingRule,
	cutoffs []CutoffRule,
) *CatalogSnapshot {
	explicit, unique := cloneNamespaces(namespaces)
	return &CatalogSnapshot{
		namespacesExplicit: explicit,
		namespaces:         unique,
		thinking:           cloneThinkingRules(thinking),
		cutoffs:            cloneCutoffRules(cutoffs),
	}
}

// StoreCatalogSnapshot atomically installs a pre-built immutable snapshot for
// model-only fallback readers.
func StoreCatalogSnapshot(snap *CatalogSnapshot) {
	catalogWriteMu.Lock()
	activeCatalog.Store(snap)
	catalogWriteMu.Unlock()
}

// ActiveCatalogSnapshot returns the current immutable catalog snapshot for
// model-only fallback lookups.
func ActiveCatalogSnapshot() *CatalogSnapshot {
	return activeCatalog.Load()
}

// ActiveModelIDNamespaces returns a copy of the active provider namespace
// forms, defaulting to DeclaredModelIDNamespaces when no catalog has installed
// a set.
func ActiveModelIDNamespaces() []providerkind.ModelIDNamespace {
	return activeCatalog.Load().ActiveNamespaces()
}

// NamespaceLookupCandidatesFor returns the normalized lookup forms for modelID
// under one known provider namespace: the raw normalized ID followed by any
// forms stripped by ns. providerkind.ModelIDNamespaceNone returns only the raw normalized ID
// and never strips another provider's namespace.
func NamespaceLookupCandidatesFor(ns providerkind.ModelIDNamespace, modelID string) []string {
	id := strings.ToLower(strings.TrimSpace(modelID))
	if id == "" {
		return nil
	}
	candidates := []string{id}
	for _, stripped := range ns.StripModelID(id) {
		if !slices.Contains(candidates, stripped) {
			candidates = append(candidates, stripped)
		}
	}
	return candidates
}

// NamespaceLookupCandidatesAny returns the normalized lookup forms for a
// model-only caller that has no provider identity: the raw normalized ID
// followed by forms stripped by ActiveModelIDNamespaces.
func NamespaceLookupCandidatesAny(modelID string) []string {
	return namespaceLookupCandidatesWith(ActiveModelIDNamespaces(), modelID)
}

func namespaceLookupCandidatesWith(namespaces []providerkind.ModelIDNamespace, modelID string) []string {
	id := strings.ToLower(strings.TrimSpace(modelID))
	if id == "" {
		return nil
	}
	candidates := []string{id}
	for _, ns := range namespaces {
		for _, stripped := range ns.StripModelID(id) {
			if !slices.Contains(candidates, stripped) {
				candidates = append(candidates, stripped)
			}
		}
	}
	return candidates
}

// DeviceSubstring preserves an unsupported selector during unrelated provider edits.
type DeviceSubstring []string

// IsZero keeps an explicitly empty match list from becoming an active rule on save.
func (s DeviceSubstring) IsZero() bool { return s == nil }

// ModelIDRuleSpec declares selectors and their validation scope.
type ModelIDRuleSpec struct {
	// Exact compares only the full ID. Models also accepts namespace-stripped IDs.
	Exact       []string
	Models      []string
	Prefixes    []string
	LegacyMatch []string
	Scopes      []string
}

// ValidateModelRuleSet validates a single catalog layer's rules: refuses
// retired match: entries, requires at least one non-blank exact ID or prefix,
// and refuses duplicate exact IDs or duplicate prefixes within the same scope.
func ValidateModelRuleSet(tableName string, specs []ModelIDRuleSpec) error {
	seenModels := make(map[string]struct{})
	seenPrefixes := make(map[string]struct{})
	for i, spec := range specs {
		if spec.LegacyMatch != nil {
			return fmt.Errorf("%s[%d]: match is not supported; use models or prefixes", tableName, i)
		}
		if len(spec.Exact) == 0 && len(spec.Models) == 0 && len(spec.Prefixes) == 0 {
			return fmt.Errorf("%s[%d]: models or prefixes is required", tableName, i)
		}
		scopes := spec.Scopes
		if len(scopes) == 0 {
			scopes = []string{""}
		}
		for _, raw := range slices.Concat(spec.Exact, spec.Models) {
			norm := strings.ToLower(strings.TrimSpace(raw))
			if norm == "" {
				return fmt.Errorf("%s[%d]: blank model id", tableName, i)
			}
			for _, scope := range scopes {
				key := scope + "\x00" + norm
				if _, exists := seenModels[key]; exists {
					return fmt.Errorf("%s[%d]: duplicate model id %q", tableName, i, raw)
				}
				seenModels[key] = struct{}{}
			}
		}
		for _, raw := range spec.Prefixes {
			norm := strings.ToLower(strings.TrimSpace(raw))
			if norm == "" {
				return fmt.Errorf("%s[%d]: blank prefix", tableName, i)
			}
			for _, scope := range scopes {
				key := scope + "\x00" + norm
				if _, exists := seenPrefixes[key]; exists {
					return fmt.Errorf("%s[%d]: duplicate prefix %q", tableName, i, raw)
				}
				seenPrefixes[key] = struct{}{}
			}
		}
	}
	return nil
}

// MatchModelRuleFor resolves modelID under a known provider namespace (where
// providerkind.ModelIDNamespaceNone never strips another provider's namespace).
func MatchModelRuleFor[T any](
	ns providerkind.ModelIDNamespace,
	modelID string,
	rules []T,
	specOf func(T) (ModelIDRuleSpec, bool),
) (T, bool) {
	return matchModelRuleCandidates(NamespaceLookupCandidatesFor(ns, modelID), rules, specOf)
}

// MatchModelRule resolves modelID for genuinely model-only callers without a
// known provider namespace, using ActiveModelIDNamespaces as fallback.
func MatchModelRule[T any](
	modelID string,
	rules []T,
	specOf func(T) (ModelIDRuleSpec, bool),
) (T, bool) {
	return matchModelRuleCandidates(NamespaceLookupCandidatesAny(modelID), rules, specOf)
}

func matchModelRuleWithNamespaces[T any](
	namespaces []providerkind.ModelIDNamespace,
	modelID string,
	rules []T,
	specOf func(T) (ModelIDRuleSpec, bool),
) (T, bool) {
	return matchModelRuleCandidates(namespaceLookupCandidatesWith(namespaces, modelID), rules, specOf)
}

// matchModelRuleCandidates enforces exact-ID precedence across all eligible
// candidates (full raw ID first, then stripped forms) before any prefix match,
// then deterministic longest matching prefix across all eligible candidates.
// Within the same candidate and key, earlier rules break ties so a local layer
// prepended before the shipped layer overrides it.
func matchModelRuleCandidates[T any](
	candidates []string,
	rules []T,
	specOf func(T) (ModelIDRuleSpec, bool),
) (T, bool) {
	var zero T
	if len(candidates) == 0 {
		return zero, false
	}
	for i, cand := range candidates {
		for _, rule := range rules {
			spec, eligible := specOf(rule)
			if !eligible {
				continue
			}
			if (i == 0 && matchesID(cand, spec.Exact)) || matchesID(cand, spec.Models) {
				return rule, true
			}
		}
	}
	var best T
	bestLen := 0
	for _, cand := range candidates {
		for _, rule := range rules {
			spec, eligible := specOf(rule)
			if !eligible {
				continue
			}
			for _, prefix := range spec.Prefixes {
				norm := strings.ToLower(strings.TrimSpace(prefix))
				if norm != "" && strings.HasPrefix(cand, norm) && len(norm) > bestLen {
					best = rule
					bestLen = len(norm)
				}
			}
		}
	}
	if bestLen > 0 {
		return best, true
	}
	return zero, false
}

func matchesID(candidate string, keys []string) bool {
	for _, key := range keys {
		if strings.ToLower(strings.TrimSpace(key)) == candidate {
			return true
		}
	}
	return false
}
