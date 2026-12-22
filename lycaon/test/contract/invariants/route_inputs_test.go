package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

func TestRouteInputs(t *testing.T) {
	const spec = "docs/openapi.yaml"
	const client = "lycaon-den/src/api/client.ts"
	const routes = "openapi: 3.1.0\npaths:\n  /v1/tasks:\n    get: "
	const operation = routes + "{operationId: readTasks}\n"
	const source = "lycaon/internal/api/routes.go"
	const server = "package api\ntype Server struct{}\nfunc (s *Server) setupRoutes() { s.GET(\"/v1/tasks\") }\n"
	const security = "security: [{bearerAuth: []}]\ncomponents:\n  securitySchemes:\n    bearerAuth: {type: http, scheme: "
	const searches = "paths:\n" +
		"  /cost: {get: {operationId: getProjectCostReport, parameters: &q [{in: query, name: q}]}}\n" +
		"  /chat: {get: {operationId: searchChatContent, parameters: *q}}\n" +
		"  /receipt: {get: {operationId: searchCommandReceiptDocument, parameters: *q}}\n" +
		"  /project: {get: {operationId: searchProjectSource, parameters: *q}}\n" +
		"  /source: {get: {operationId: searchSourceView, parameters: "
	checkInputs(t, specsync.Family, []inputPair{
		{
			name: "routes-match-the-server-both-ways",
			files: map[string]string{
				"lycaon/internal/api/operations.generated.go": "package api\n",
				spec: operation + "components: {schemas: {Task: {type: object}}}\n",
			},
			input:   source,
			valid:   server,
			invalid: strings.Replace(server, " }", "; s.GET(\"/extra\") }", 1),
			sites:   []invariants.Finding{{File: "internal/api/routes.go", Line: 3, Key: "GET /extra"}},
		},
		{
			name: "routes-have-operation-ids", input: spec,
			valid: operation, invalid: routes + "{}\n",
			sites: []invariants.Finding{{File: spec, Line: 4, Key: "GET /v1/tasks"}},
		},
		{
			name: "route-security", input: spec,
			valid: routes + "{security: [{bearerAuth: []}]}\n", invalid: routes + "{security: []}\n",
			sites: []invariants.Finding{{File: spec, Line: 4, Key: "GET /v1/tasks"}},
		},
		{
			name: "bearer-security-scheme", input: spec,
			valid: security + "bearer}\n", invalid: security + "basic}\n",
			sites: []invariants.Finding{{File: spec, Line: 4, Key: "bearerAuth"}},
		},
		{
			name: "client-methods-are-operations", input: client, files: map[string]string{spec: operation},
			valid:   "export interface LycaonClient {\n  readTasks(): void;\n}\n",
			invalid: "export interface LycaonClient {\n  readTask(): void;\n}\n",
			sites:   []invariants.Finding{{File: client, Line: 2, Key: "readTask"}},
		},
		{
			name: "query-parameters-follow-conventions", input: spec,
			valid:   "paths: {/v1/workers: {get: {parameters: [{name: project_id, in: query}]}}}\n",
			invalid: "paths: {/v1/workers: {get: {parameters: []}}}\n",
			sites:   []invariants.Finding{{File: spec, Line: 1, Key: "GET /v1/workers"}},
		},
		{
			name: "search-endpoints-take-q", input: spec,
			valid: searches + "*q}}\n", invalid: searches + "[]}}\n",
			sites: []invariants.Finding{{File: spec, Line: 6, Key: "GET /source"}},
		},
	})
}
