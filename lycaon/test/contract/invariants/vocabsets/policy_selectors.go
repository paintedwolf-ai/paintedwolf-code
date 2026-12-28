package vocabsets

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

func policyCatalog(r *invariants.Run) (hintregistry.SelectorCatalog, error) {
	var catalog hintregistry.SelectorCatalog
	const root = "lycaon/config/"
	if err := config.DecodeYAML(r.Bytes(root+string(config.NativeTools)), &catalog.Manifest); err != nil {
		return catalog, err
	}
	schemas, err := toolschema.LoadSchemaDir(r.Path(root + string(config.ToolSchemasDir)))
	if err != nil {
		return catalog, err
	}
	catalog.Schemas = schemas.Tools
	return catalog, nil
}

type selectorProof struct {
	checked int
	derived int
	issues  []string
}

func (p *selectorProof) check(catalog hintregistry.SelectorCatalog, file string, rule *oarcore.Rule, derived bool) {
	for _, clause := range rule.Selector {
		p.checked++
		names := slices.Sorted(slices.Values(clause.Values))
		for i, name := range names {
			if _, ok := catalog.Schemas[name]; !ok {
				p.issues = append(p.issues, fmt.Sprintf("%s: selector refers to unknown tool %q", file, name))
			}
			if i > 0 && names[i-1] == name {
				p.issues = append(p.issues, fmt.Sprintf("%s: repeated tool %q", file, name))
			}
		}
		if derived {
			p.derived++
			continue
		}
		if len(names) < 2 {
			continue
		}
		for _, groups := range []map[string][]string{catalog.Manifest.Native, catalog.Manifest.ToolClasses, catalog.Manifest.Families} {
			for group, members := range groups {
				if len(members) == len(names) && slices.Equal(names, slices.Sorted(slices.Values(members))) {
					p.issues = append(p.issues, fmt.Sprintf("%s: literal tools duplicate group %q", file, group))
				}
			}
		}
	}
}

func policySelectorsFollowSchemas(r *invariants.Run) {
	proof := dependencyReads(r).selectors
	for _, issue := range proof.issues {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s", issue)
	}
	r.Expect(proof.checked, "compiled tool selectors")
	r.Expect(proof.derived, "declared stock tool selectors")
}
