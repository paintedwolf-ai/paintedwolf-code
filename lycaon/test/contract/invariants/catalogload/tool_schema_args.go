package catalogload

import (
	"sort"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var toolSchemaArgs = []invariants.Invariant{{
	Name:    "tool-schema-properties-are-described",
	Claim:   "Each tool argument property must declare its description.",
	Anchors: []invariants.Anchor{invariants.Func("internal/toolschema", "LoadSchemaDirWithOperations")},
	Check: func(r *invariants.Run) {
		cfg, err := toolschema.LoadSchemaDirWithOperations(r.Path(schemasDir))
		r.Must(err)
		r.Expect(len(cfg.Tools), "tool schemas")
		names := make([]string, 0, len(cfg.Tools))
		for name := range cfg.Tools {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			entry := cfg.Tools[name]
			site := schemaSite(r, name)
			if strings.TrimSpace(entry.Description) == "" {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: tool description is empty", name)
			}
			if entry.Schema == nil {
				continue
			}
			doc := invariants.YAML(r, site.File).Child(r, "schema")
			checkProperties(r, name, doc, "properties")
			checkProperties(r, name+".$defs", doc, "$defs")
		}
	},
}}

func checkProperties(r *invariants.Run, prefix string, doc invariants.Document, group string) {
	var obj map[string]any
	r.Must(doc.Node.Decode(&obj))
	props, _ := obj[group].(map[string]any)
	for key, raw := range props {
		name := prefix + "." + key
		node := doc.Child(r, group, key)
		site := snib.InputSite{File: doc.File, Line: node.Node.Line, Key: name}
		child, ok := raw.(map[string]any)
		if !ok {
			r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: property schema must be a map with description", name)
			continue
		}
		desc, _ := child["description"].(string)
		if strings.TrimSpace(desc) == "" {
			r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: missing description", name)
		}
		checkProperties(r, name, node, "properties")
		if _, ok := child["items"].(map[string]any); ok {
			checkProperties(r, name+"[]", node.Child(r, "items"), "properties")
		}
	}
}
