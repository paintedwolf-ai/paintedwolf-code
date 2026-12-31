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
		"  /chat: {get: {operationId: searchChatContent, parameters: &q [{in: query, name: q}]}}\n" +
		"  /added: {get: {operationId: searchAdded, parameters: "
	const report = "  /cost-report: {get: {operationId: getProjectCostReport, parameters: "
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
			sites:   []invariants.Finding{{File: "lycaon/internal/api/routes.go", Line: 3, Column: 54, Key: "GET /extra"}},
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
			valid:   "paths: {/v1/workers: {get: {parameters: [{name: project_id, in: query, required: true}]}}}\n",
			invalid: "paths: {/v1/workers: {get: {parameters: []}}}\n",
			sites:   []invariants.Finding{{File: spec, Line: 1, Key: "GET /v1/workers"}},
		},
		{
			name: "search-endpoints-take-q", input: spec,
			valid: searches + "*q}}\n" + report + "*q}}\n", invalid: searches + "[]}}\n" + report + "[]}}\n",
			sites: []invariants.Finding{{File: spec, Line: 3, Key: "GET /added"}, {File: spec, Line: 4, Key: "GET /cost-report"}},
		},
	})
}

func TestHandlerInputs(t *testing.T) {
	const spec = "paths: {/task: {post: {operationId: saveTask, responses: "
	const notices = "lycaon/config/packs/painted-wolf/platform/host/user-notices/"
	base := inputPair{
		name: "handlers-emit-only-declared-errors",
		files: map[string]string{
			"lycaon/pkg/api/api.go": `package api
type ApiErrorCode string
const Invalid ApiErrorCode = "invalid_request"
type ErrorResponse struct{ Code ApiErrorCode; Details map[string]any }
`,
			"lycaon/internal/api/operations.generated.go": `package api
type operation struct{ ID, Method, Path string }
var save = operation{ID:"saveTask", Method:"POST", Path:"/task"}
`,
			"lycaon/internal/api/server.go": `package api
import wire "github.com/lycaon/lycaon/pkg/api"
type Server struct{}
func (s *Server) registerV1Operation(_ operation, _ func()) {}
func (s *Server) setupRoutes() { s.registerV1Operation(save, handle) }
func send(wire.ErrorResponse) {}
func handle() { send(wire.ErrorResponse{Code: wire.Invalid}) }
func dynamic() string { return "reason" }
`,
			notices + "defaults.yaml":        "title: Failed\nmessage: Failed\nsuggested_action: Retry\n",
			notices + "invalid_request.yaml": "user_visible: false\n",
		},
		input:   "docs/openapi.yaml",
		valid:   spec + "{'400': {}}}}}\n",
		invalid: spec + "{'200': {}}}}}\n",
		sites:   []invariants.Finding{{File: "lycaon/internal/api/server.go", Line: 5, Column: 55, Key: "saveTask"}},
	}
	const server = "lycaon/internal/api/server.go"
	const source = server
	body := base.files[source]
	base.files[base.input] = base.valid
	derived := func(needle, replacement, key string, line, col int) inputPair {
		return inputPair{name: base.name, files: base.files, input: source, valid: body, invalid: strings.Replace(body, needle, replacement, 1),
			sites: []invariants.Finding{{File: server, Line: line, Column: col, Key: key}}}
	}
	const notice = notices + "invalid_request.yaml"
	const httpNotice = noticeCopy + "surfaces: [http]\n"
	checkInputs(t, specsync.Family, []inputPair{
		base,
		derived("save, handle)", "save, handle); s.registerV1Operation(operation{}, handle)", "registration:setupRoutes", 5, 92),
		derived("wire.Invalid", "wire.ApiErrorCode(dynamic())", "code:handle", 7, 72),
		derived("wire.Invalid", `wire.Invalid, Details: map[string]any{"reason": "required"}`, "invalid_request.reason", 5, 55),
		derived("wire.Invalid", `wire.Invalid, Details: map[string]any{dynamic(): "required"}`, "details:handle", 7, 92),
		{name: base.name, files: base.files, input: notice, valid: httpNotice, invalid: httpNotice + "context_schema: {optional: [reason]}",
			sites: []invariants.Finding{{File: notice, Line: 1, Key: "invalid_request.reason"}}},
	})
}
