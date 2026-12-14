package vocabsets

import (
	"fmt"
	"path"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

// Policy dependencies are a projection only when the production compiler
// resolves every read against the declared engine environment and each
// listed dependency is actually read by that specific rule.
type policyDependencies struct {
	proved map[string]bool
	issues []string
}

func dependencyReads(r *invariants.Run) policyDependencies {
	return invariants.Part(r.Corpus, "vocab-sets compiled policy dependencies", func() (policyDependencies, error) {
		result := policyDependencies{proved: map[string]bool{}}
		profile, err := oar.ParseEngineDeclarationShape(r.Bytes("lycaon/config/" + string(config.OARProfile)))
		if err != nil {
			return result, err
		}
		env, err := profile.Environment()
		if err != nil {
			return result, err
		}
		const root = "lycaon/config/packs/painted-wolf"
		for _, file := range r.Tree(root, ".yaml", ".yml") {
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
			rule, _, err := oarcore.LoadDocument(raw, env)
			if err != nil {
				result.issues = append(result.issues, fmt.Sprintf("%s: %v", rel, err))
				continue
			}
			if rule == nil || len(rule.RequiresFacts) == 0 {
				continue
			}
			seen := map[string]bool{}
			complete := true
			for _, name := range rule.RequiresFacts {
				if !rule.Refs[name] || seen[name] {
					complete = false
					result.issues = append(result.issues, fmt.Sprintf("%s: %s has unused or repeated dependency %q", rel, rule.ID, name))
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
	for _, issue := range checked.issues {
		r.Report("%s", issue)
	}
}
