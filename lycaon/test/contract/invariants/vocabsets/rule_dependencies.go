package vocabsets

import (
	"fmt"
	"path"
	"slices"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Policy dependencies are a projection only when the production compiler
// resolves every read against the declared engine environment and each
// listed dependency is actually read by that specific rule.
type policyDependencies struct {
	selectors selectorProof
	proved    map[string]bool
	issues    []setIssue
}

func dependencyReads(r *invariants.Run) policyDependencies {
	return invariants.FamilyPart(r.Corpus, "vocab-sets compiled policy dependencies", func() (policyDependencies, error) {
		result := policyDependencies{proved: map[string]bool{}}
		profile, err := oar.ParseEngineDeclarationShape(r.Bytes("lycaon/config/" + string(config.OARProfile)))
		if err != nil {
			return result, err
		}
		env, err := profile.Environment()
		if err != nil {
			return result, err
		}
		catalog, err := policyCatalog(r)
		if err != nil {
			return result, err
		}
		const root = "lycaon/config/packs/painted-wolf"
		files := r.Tree(root, ".yaml", ".yml")
		// site locates a root field of a pack file, or its first line.
		site := func(file, field string) snib.InputSite {
			doc := invariants.YAML(r, file).Node
			at := snib.InputSite{File: file, Line: doc.Line, Key: file + ":" + field}
			for i := 0; i+1 < len(doc.Content); i += 2 {
				if doc.Content[i].Value == field {
					at.Line = doc.Content[i].Line
				}
			}
			return at
		}
		steps := map[string]*oar.NextSteps{}
		for _, file := range files {
			if match, _ := path.Match("*/host/next-steps/*.yaml", file.Rel); !match {
				continue
			}
			catalog, err := oar.DecodeNextSteps(file.Bytes())
			if err != nil {
				return result, fmt.Errorf("%s: %w", file.Rel, err)
			}
			steps[file.Rel] = catalog
		}
		passages, err := oarcopy.ParsePassages(r.Bytes("lycaon/config/" + string(config.PolicyPassages)))
		if err != nil {
			return result, err
		}
		for _, file := range files {
			if match, _ := path.Match("*/policy/*.yaml", file.Rel); !match {
				continue
			}
			rel := root + "/" + file.Rel
			var raw map[string]any
			if err := yaml.Unmarshal(file.Bytes(), &raw); err != nil {
				return result, fmt.Errorf("%s: %w", rel, err)
			}
			if _, ok := raw["spec_version"]; !ok {
				continue
			}
			selector, _ := raw["selector"].(map[string]any)
			_, derived := selector["x-paintedwolf-tools"]
			if err := catalog.Lower(raw); err != nil {
				result.selectors.issues = append(result.selectors.issues, setIssue{site(rel, "selector"), err.Error()})
				continue
			}
			rule, _, err := oarcore.LoadDocument(raw, env)
			if err != nil {
				result.issues = append(result.issues, setIssue{site(rel, "rule"), err.Error()})
				continue
			}
			if rule == nil {
				continue
			}
			result.selectors.check(catalog, rel, site(rel, "selector").Line, rule, derived)
			if rule.Refs[oar.NextStepsFact] {
				entry := path.Join(path.Dir(path.Dir(file.Rel)), "host/next-steps", rule.ID+".yaml")
				if catalog := steps[entry]; catalog != nil {
					if err := collectStepReads(rule, catalog.Steps); err != nil {
						result.issues = append(result.issues, setIssue{site(root+"/"+entry, "steps"), err.Error()})
						continue
					}
				}
			}
			// The host binds the pack's words outside the core rule.
			var host struct {
				Reasons *oarcopy.ReasonTable `yaml:"x-paintedwolf-reasons"`
			}
			if err := yaml.Unmarshal(file.Bytes(), &host); err != nil {
				return result, fmt.Errorf("%s: %w", rel, err)
			}
			words := host.Reasons.References()
			for name := range rule.Refs {
				words = append(words, passages.References(name)...)
			}
			for _, name := range words {
				rule.Refs[name] = true
			}
			if len(rule.RequiresFacts) == 0 {
				continue
			}
			seen := map[string]bool{}
			complete := true
			for _, name := range rule.RequiresFacts {
				if !rule.Refs[name] || seen[name] {
					complete = false
					at := site(rel, "requires_facts")
					at.Key = rel + ":" + name
					result.issues = append(result.issues, setIssue{at, fmt.Sprintf("%s has unused or repeated dependency %q", rule.ID, name)})
				}
				seen[name] = true
			}
			if complete {
				result.proved[rel] = true
			}
		}
		return result, nil
	})
}

func policyDependenciesFollowReads(r *invariants.Run) {
	checked := dependencyReads(r)
	r.Expect(len(checked.proved), "compiled policy dependency sets")
	reportIssues(r, checked.issues)
}

// Bound recovery copy reads these dependencies outside the core rule.
func collectStepReads(rule *oarcore.Rule, steps []oar.NextStep) error {
	for _, step := range steps {
		refs, err := step.FactReferences()
		if err != nil {
			return err
		}
		for _, ref := range refs {
			if !rule.Refs[ref] && ref != "tool" && !slices.Contains(rule.RequiresFacts, ref) {
				return fmt.Errorf("next step reads undeclared fact %q", ref)
			}
			rule.Refs[ref] = true
		}
		if err := collectStepReads(rule, step.Or); err != nil {
			return err
		}
	}
	return nil
}
