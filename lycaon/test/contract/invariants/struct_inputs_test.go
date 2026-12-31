package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

func TestStructInputs(t *testing.T) {
	const api = "lycaon/pkg/api/task.go"
	const spec = "docs/openapi.yaml"
	const types = "lycaon-den/src/api/types.ts"
	const schema = "components:\n  schemas:\n    Task: {type: object, required: [name], properties: {name: {type: string}}}\n"
	const generated = "        Task: {\n            name: string;\n        };\n"
	const tagged = "package api\ntype Task struct { Name string `json:\"name\"` }\n"
	const plain = "package api\ntype Task struct { Name string }\n"
	const reasons = "lycaon/test/contract/internal/wirespec/reasons.go"
	const reasonsHeader = "package wirespec\nvar StructOneOfCarrier = map[string]string{}\nvar StructGoInternal = map[string]string"
	typeSite := []invariants.Finding{{File: "lycaon/pkg/api/task.go", Line: 2, Column: 6, Key: "Task"}}
	fieldSite := []invariants.Finding{{File: "lycaon/pkg/api/task.go", Line: 2, Column: 20, Key: "Task.Name"}}
	checkInputs(t, specsync.Family, []inputPair{
		{
			name: "wire-structs-match-openapi-and-types", input: types, files: map[string]string{api: tagged, spec: schema},
			valid: generated, invalid: "        Task: {\n            name?: string;\n        };\n", sites: typeSite,
		},
		{
			name: "tagged-structs-reach-the-wire", input: types, files: map[string]string{api: tagged, spec: schema},
			valid: generated, invalid: "export type Other = string;\n", sites: typeSite,
		},
		{
			name: "untagged-structs-are-accounted", input: api,
			valid: tagged, invalid: plain, sites: typeSite,
		},
		{
			name: "embedded-structs-are-accounted", input: api,
			valid:   "package api\ntype Task struct { Detail `json:\"-\"` }\ntype Detail struct{}\n",
			invalid: "package api\ntype Task struct { Detail }\ntype Detail struct{}\n", sites: typeSite,
		},
		{
			name: "struct-exemptions-are-live", input: reasons, files: map[string]string{api: tagged},
			valid:   reasonsHeader + "{\"Task\": \"internal\"}\n",
			invalid: reasonsHeader + "{\"Removed\": \"internal\"}\n",
			sites:   []invariants.Finding{{File: "lycaon/test/contract/internal/wirespec/reasons.go", Line: 3, Column: 42, Key: "Removed"}},
		},
		{
			name: "openapi-objects-have-go-types", input: spec, files: map[string]string{api: tagged, types: generated},
			valid: schema, invalid: schema + "    Missing: {type: object}\n",
			sites: []invariants.Finding{{File: spec, Line: 4, Key: "Missing"}},
		},
		{
			name: "exported-wire-fields-have-json-tags", input: api,
			valid: tagged, invalid: plain, sites: fieldSite,
		},
		{
			name: "message-request-assembly-off-wire", input: api,
			files:   map[string]string{spec: "components:\n  schemas:\n    Message: {type: object, properties: {name: {type: string}}}\n"},
			valid:   "package api\ntype Message struct { RequestAssembly any `json:\"-\"` }\n",
			invalid: "package api\ntype Message struct { RequestAssembly any `json:\"request_assembly\"` }\n",
			sites:   []invariants.Finding{{File: "lycaon/pkg/api/task.go", Line: 2, Column: 23, Key: "Message.RequestAssembly"}},
		},
		{
			name: "json-tags-are-snake-case", input: api,
			valid: tagged, invalid: "package api\ntype Task struct { Name string `json:\"taskName\"` }\n", sites: fieldSite,
		},
	})
}
