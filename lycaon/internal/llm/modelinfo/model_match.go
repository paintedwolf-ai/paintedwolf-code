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

type modelRulesSnapshot struct {
	namespacesExplicit bool
	namespaces         []providerkind.ModelIDNamespace
	thinking           []ThinkingRule
}

func (s *modelRulesSnapshot) activeNamespaces() []providerkind.ModelIDNamespace {
	if s != nil && s.namespacesExplicit {
		return slices.Clone(s.namespaces)
	}
	return DeclaredModelIDNamespaces()
}

var (
	modelRulesWriteMu sync.Mutex
	activeModelRules  atomic.Pointer[modelRulesSnapshot]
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
		own[i].LegacyMatch = append([]string(nil), own[i].LegacyMatch...)
		own[i].Controls = own[i].Controls.Clone()
	}
	return own
}

// SetCatalogRules atomically replaces both the active provider namespace set
// and the active thinking rule table from one validated catalog generation.
// A non-nil empty namespaces slice installs an empty active namespace set.
func SetCatalogRules(namespaces []providerkind.ModelIDNamespace, thinking []ThinkingRule) {
	explicit, unique := cloneNamespaces(namespaces)
	snap := &modelRulesSnapshot{
		namespacesExplicit: explicit,
		namespaces:         unique,
		thinking:           cloneThinkingRules(thinking),
	}
	modelRulesWriteMu.Lock()
	activeModelRules.Store(snap)
	modelRulesWriteMu.Unlock()
}

// SetModelIDNamespaces installs the unique non-empty namespace forms declared
// by the active provider kind catalog. A nil slice resets to the declared
// default set; a non-nil empty slice installs an empty active namespace set.
func SetModelIDNamespaces(namespaces []providerkind.ModelIDNamespace) {
	explicit, unique := cloneNamespaces(namespaces)
	modelRulesWriteMu.Lock()
	prev := activeModelRules.Load()
	var thinking []ThinkingRule
	if prev != nil {
		thinking = prev.thinking
	}
	activeModelRules.Store(&modelRulesSnapshot{
		namespacesExplicit: explicit,
		namespaces:         unique,
		thinking:           thinking,
	})
	modelRulesWriteMu.Unlock()
}

// ActiveModelIDNamespaces returns a copy of the active provider namespace
// forms, defaulting to DeclaredModelIDNamespaces when no catalog has installed
// a set.
func ActiveModelIDNamespaces() []providerkind.ModelIDNamespace {
	return activeModelRules.Load().activeNamespaces()
}

var bedrockGeoPrefixes = []string{
	"us-gov.", "apac.", "global.", "us.", "eu.", "ap.", "jp.", "au.", "ca.", "sa.", "me.", "af.",
}

var bedrockVendorPrefixes = []string{
	"anthropic.", "amazon.", "meta.", "mistral.", "deepseek.", "openai.", "qwen.",
	"cohere.", "ai21.", "stability.", "writer.", "luma.", "twelvelabs.", "google.",
	"moonshot.", "zai.", "minimax.", "nvidia.",
}

// StripModelIDNamespace returns the normalized model ID forms produced by
// stripping ns from modelID, in order from most-specific to bare ID.
func StripModelIDNamespace(ns providerkind.ModelIDNamespace, modelID string) []string {
	id := strings.ToLower(strings.TrimSpace(modelID))
	if id == "" {
		return nil
	}
	switch ns {
	case providerkind.ModelIDNamespaceFireworksAccount:
		rest, ok := strings.CutPrefix(id, "accounts/")
		if !ok {
			return nil
		}
		for _, segment := range []string{"/models/", "/routers/"} {
			account, model, found := strings.Cut(rest, segment)
			if found && account != "" && !strings.Contains(account, "/") && model != "" {
				return []string{model}
			}
		}
		return nil
	case providerkind.ModelIDNamespaceCloudflareScoped:
		var rest string
		var ok bool
		if rest, ok = strings.CutPrefix(id, "@cf/"); !ok {
			rest, ok = strings.CutPrefix(id, "@hf/")
		}
		if !ok {
			return nil
		}
		vendor, model, ok := strings.Cut(rest, "/")
		if !ok || vendor == "" || model == "" {
			return nil
		}
		return []string{model}
	case providerkind.ModelIDNamespaceVendorSlash:
		vendor, model, ok := strings.Cut(id, "/")
		if !ok || vendor == "" || model == "" || strings.HasPrefix(vendor, "@") || strings.Contains(model, "/") {
			return nil
		}
		return []string{model}
	case providerkind.ModelIDNamespaceBedrockProfile:
		var out []string
		cur := id
		for _, geo := range bedrockGeoPrefixes {
			if after, ok := strings.CutPrefix(cur, geo); ok && after != "" {
				out = append(out, after)
				cur = after
				break
			}
		}
		for _, vendor := range bedrockVendorPrefixes {
			if after, ok := strings.CutPrefix(cur, vendor); ok && after != "" {
				out = append(out, after)
				break
			}
		}
		return out
	default:
		return nil
	}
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
	for _, stripped := range StripModelIDNamespace(ns, id) {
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
		for _, stripped := range StripModelIDNamespace(ns, id) {
			if !slices.Contains(candidates, stripped) {
				candidates = append(candidates, stripped)
			}
		}
	}
	return candidates
}

// ModelIDRuleSpec describes the exact IDs, prefixes, and retired match field of
// one catalog rule for shared validation.
type ModelIDRuleSpec struct {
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
		if len(spec.LegacyMatch) > 0 {
			return fmt.Errorf("%s[%d]: match is not supported; use models or prefixes", tableName, i)
		}
		if len(spec.Models) == 0 && len(spec.Prefixes) == 0 {
			return fmt.Errorf("%s[%d]: models or prefixes is required", tableName, i)
		}
		scopes := spec.Scopes
		if len(scopes) == 0 {
			scopes = []string{""}
		}
		for _, raw := range spec.Models {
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
	specOf func(T) (models, prefixes []string, eligible bool),
) (T, bool) {
	return matchModelRuleCandidates(NamespaceLookupCandidatesFor(ns, modelID), rules, specOf)
}

// MatchModelRule resolves modelID for genuinely model-only callers without a
// known provider namespace, using ActiveModelIDNamespaces as fallback.
func MatchModelRule[T any](
	modelID string,
	rules []T,
	specOf func(T) (models, prefixes []string, eligible bool),
) (T, bool) {
	return matchModelRuleCandidates(NamespaceLookupCandidatesAny(modelID), rules, specOf)
}

func matchModelRuleWithNamespaces[T any](
	namespaces []providerkind.ModelIDNamespace,
	modelID string,
	rules []T,
	specOf func(T) (models, prefixes []string, eligible bool),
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
	specOf func(T) (models, prefixes []string, eligible bool),
) (T, bool) {
	var zero T
	if len(candidates) == 0 {
		return zero, false
	}
	for _, cand := range candidates {
		for _, rule := range rules {
			models, _, eligible := specOf(rule)
			if !eligible {
				continue
			}
			for _, exact := range models {
				if norm := strings.ToLower(strings.TrimSpace(exact)); norm != "" && cand == norm {
					return rule, true
				}
			}
		}
	}
	var best T
	bestLen := 0
	for _, cand := range candidates {
		for _, rule := range rules {
			_, prefixes, eligible := specOf(rule)
			if !eligible {
				continue
			}
			for _, prefix := range prefixes {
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
