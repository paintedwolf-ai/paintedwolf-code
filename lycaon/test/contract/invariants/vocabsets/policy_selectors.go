package vocabsets

import (
	"fmt"
	"slices"

	"github.com/paintedwolf-ai/snib"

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
	issues  []setIssue
}

func (p *selectorProof) check(catalog hintregistry.SelectorCatalog, file string, line int, rule *oarcore.Rule, derived bool) {
	for _, clause := range rule.Selector {
		p.checked++
		names := slices.Sorted(slices.Values(clause.Values))
		for i, name := range names {
			// A class also selects the row operations that the manifest puts in it.
			_, tool := catalog.Schemas[name]
			if _, operation := catalog.Manifest.RowOperationClasses[name]; !tool && !operation {
				p.issues = append(p.issues, setIssue{snib.InputSite{File: file, Line: line, Key: file + ":" + name}, fmt.Sprintf("selector refers to unknown tool %q", name)})
			}
			if i > 0 && names[i-1] == name {
				p.issues = append(p.issues, setIssue{snib.InputSite{File: file, Line: line, Key: file + ":" + name}, fmt.Sprintf("repeated tool %q", name)})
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
					p.issues = append(p.issues, setIssue{snib.InputSite{File: file, Line: line, Key: file + ":" + group}, fmt.Sprintf("literal tools duplicate group %q", group)})
				}
			}
		}
	}
}

func policySelectorsFollowSchemas(r *invariants.Run) {
	proof := dependencyReads(r).selectors
	reportIssues(r, proof.issues)
	r.Expect(proof.checked, "compiled tool selectors")
	r.Expect(proof.derived, "declared stock tool selectors")
}
