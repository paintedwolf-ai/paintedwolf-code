package prompts

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/readerfactspec"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ReaderFactConsumerIndex maps declared Reader scalar names, family patterns,
// and raw parsed variable references to the sorted stock template and skill
// unit IDs that reference them.
type ReaderFactConsumerIndex struct {
	Scalars         map[string][]string
	Families        map[string][]string
	Raw             map[string][]string
	DeclaredScalars map[string]bool
}

// ConsumersForScalar returns the sorted stock template/skill unit IDs reading name.
func (idx ReaderFactConsumerIndex) ConsumersForScalar(name string) []string {
	return append([]string(nil), idx.Scalars[name]...)
}

// ConsumersForFamily returns the sorted stock template/skill unit IDs reading pattern.
func (idx ReaderFactConsumerIndex) ConsumersForFamily(pattern string) []string {
	return append([]string(nil), idx.Families[pattern]...)
}

// RawConsumersFor returns the sorted stock template/skill unit IDs whose parsed
// template expressions reference ref (exact match or dotted child path ref.*),
// before declared-only Reader filtering.
func (idx ReaderFactConsumerIndex) RawConsumersFor(ref string) []string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	prefix := ref + "."
	set := make(map[string]bool)
	for rawRef, units := range idx.Raw {
		if rawRef == ref || strings.HasPrefix(rawRef, prefix) {
			for _, u := range units {
				set[u] = true
			}
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for u := range set {
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

// HasDeclaredScalar reports whether name is a declared Reader scalar fact
// (distinguishing an actual Reader alias from an unrelated same-spelled variable).
func (idx ReaderFactConsumerIndex) HasDeclaredScalar(name string) bool {
	return idx.DeclaredScalars[strings.TrimSpace(name)]
}

// ResolveReference classifies a parsed template variable path against v,
// returning whether it names a declared scalar or family pattern.
func (v ReaderFactVocabulary) ResolveReference(ref string) (ReaderBindingKind, string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", false
	}
	if _, ok := v.Scalars[ref]; ok {
		return ReaderBindingScalar, ref, true
	}
	for _, fam := range v.Families {
		if familyMatchesReference(v, fam, ref) {
			return ReaderBindingFamily, fam.Pattern, true
		}
	}
	if root, _, hasDot := strings.Cut(ref, "."); hasDot {
		if _, ok := v.Scalars[root]; ok {
			return ReaderBindingScalar, root, true
		}
	}
	return "", "", false
}

func familyMatchesReference(v ReaderFactVocabulary, fam readerfactspec.Family, ref string) bool {
	var member string
	var matched bool
	if fam.Nested {
		if ref == fam.Prefix {
			return true
		}
		member, matched = strings.CutPrefix(ref, fam.Prefix+".")
		if matched {
			member, _, _ = strings.Cut(member, ".")
		}
	} else {
		member, matched = strings.CutPrefix(ref, fam.Prefix)
	}
	if !matched || member == "" {
		return false
	}
	switch fam.Over {
	case "tools":
		if fam.Prefix == "receipt_kind" {
			return v.ReceiptTools[member]
		}
		return v.Tools[member]
	case "evidence_kinds":
		return v.EvidenceKinds[member]
	case "skills":
		return v.Skills[member]
	case "command_programs":
		return toolcontract.IsDeclaredCommandProgram(member)
	default:
		return false
	}
}

// IndexReaderFactConsumers parses every stock template and skill unit in eff
// with the pongo template parser and records raw variable references plus
// declared Reader scalars and families each shipped unit reads.
func IndexReaderFactConsumers(eff *extpacks.EffectiveCatalog) (ReaderFactConsumerIndex, error) {
	if eff == nil {
		return ReaderFactConsumerIndex{}, fmt.Errorf("reader consumer index: nil effective catalog")
	}
	vocab, err := BuildReaderFactVocabulary(eff)
	if err != nil {
		return ReaderFactConsumerIndex{}, err
	}

	scalarSets := make(map[string]map[string]bool)
	familySets := make(map[string]map[string]bool)
	rawSets := make(map[string]map[string]bool)

	indexSource := func(unitID, source string) {
		for _, ref := range pongoplain.VariableReferences(source) {
			trimmed := strings.TrimSpace(ref)
			if trimmed == "" {
				continue
			}
			if rawSets[trimmed] == nil {
				rawSets[trimmed] = make(map[string]bool)
			}
			rawSets[trimmed][unitID] = true

			kind, target, ok := vocab.ResolveReference(trimmed)
			if !ok {
				continue
			}
			switch kind {
			case ReaderBindingScalar:
				if scalarSets[target] == nil {
					scalarSets[target] = make(map[string]bool)
				}
				scalarSets[target][unitID] = true
			case ReaderBindingFamily:
				if familySets[target] == nil {
					familySets[target] = make(map[string]bool)
				}
				familySets[target][unitID] = true
			}
		}
	}

	for _, id := range eff.LoadedUnitIDs() {
		u, ok := eff.Loaded[id]
		if !ok || !eff.StockAuthority(u.WinnerPackID) {
			continue
		}
		switch {
		case strings.HasPrefix(id, "agents/prompts/"),
			strings.HasPrefix(id, "shared/partials/"),
			strings.HasPrefix(id, "shared/archetypes/"):
			indexSource(id, string(u.Content))
		case strings.HasPrefix(id, "shared/units/"):
			indexSource(id, string(promptunit.Body(u.Content)))
		case strings.HasPrefix(id, "guidance/") && !strings.HasPrefix(id, "guidance/gate-feedback/"):
			if path, ok := eff.UnitPath(id); ok && !strings.HasSuffix(path.String(), ".md") {
				continue
			}
			indexSource(id, string(u.Content))
		}
	}

	loadedSkills, skillDiags := extpacks.LoadEffectiveSkills(eff)
	for _, diag := range skillDiags {
		if diag.Severity == extpacks.SeverityError && eff.StockAuthority(diag.PackID) {
			return ReaderFactConsumerIndex{}, fmt.Errorf("load stock skill %s: %s", diag.UnitID, diag.Message)
		}
	}
	if err := indexStockSkillConsumers(eff, loadedSkills, indexSource); err != nil {
		return ReaderFactConsumerIndex{}, err
	}

	declaredScalars := make(map[string]bool, len(vocab.Scalars))
	for name := range vocab.Scalars {
		declaredScalars[name] = true
	}

	return ReaderFactConsumerIndex{
		Scalars:         flattenStringSets(scalarSets),
		Families:        flattenStringSets(familySets),
		Raw:             flattenStringSets(rawSets),
		DeclaredScalars: declaredScalars,
	}, nil
}

func indexStockSkillConsumers(
	eff *extpacks.EffectiveCatalog,
	loadedSkills []skills.Skill,
	indexSource func(unitID, source string),
) error {
	for _, sk := range loadedSkills {
		if sk.UserProvided || !eff.StockAuthority(sk.PackID) {
			continue
		}
		unitID := "skills/" + sk.Name
		indexSource(unitID, sk.Body)
		for _, res := range sk.MarkdownResources() {
			raw, err := sk.ReadResource(res)
			if err != nil {
				return fmt.Errorf("read stock skill resource %s/%s: %w", unitID, res, err)
			}
			indexSource(unitID+"/"+res, string(raw))
		}
	}
	return nil
}

func flattenStringSets(in map[string]map[string]bool) map[string][]string {
	out := make(map[string][]string, len(in))
	for name, set := range in {
		items := make([]string, 0, len(set))
		for id := range set {
			items = append(items, id)
		}
		sort.Strings(items)
		out[name] = items
	}
	return out
}
