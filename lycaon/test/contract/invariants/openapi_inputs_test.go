package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

func TestOpenAPIInputs(t *testing.T) {
	const spec = "docs/openapi.yaml"
	const header = "openapi: 3.1.0\n"
	const op = header + "paths:\n  /v1/tasks:\n    get: {operationId: readTasks, $}\n"
	const field = header + "paths: {/v1/tasks: {get: {}}}\ncomponents:\n  schemas:\n    Task:\n      properties: {$}\n"
	const body = "requestBody: {content: {application/json: {schema: {type: object, $}}}}"
	const write = header + "paths:\n  /v1/tasks:\n    post: {operationId: saveTasks, " + body + "}\n"
	events := map[string]string{"docs/openapi/vocab/EventTopic.yaml": "values: []\n"}
	var pairs []inputPair
	for _, row := range []struct {
		name, source, bad, good, key string
		line                         int
	}{
		{"openapi-path-parameters", strings.Replace(op, "tasks:", "tasks/{id}:", 1), "parameters: []", "parameters: [{in: path, name: id, required: true}]", "GET /v1/tasks/{id}", 4},
		{"openapi-query-parameters", op, "parameters: [{in: query, name: term}]", "parameters: [{in: query, name: q}]", "GET /v1/tasks", 4},
		{"openapi-status-codes-and-bodies", op, "responses: {'201': {}}", "responses: {'204': {}}", "GET /v1/tasks", 4},
		{"openapi-operation-ids", strings.Replace(op, "readTasks, $", "$", 1), "ReadTasks", "readTasks", "GET /v1/tasks", 4},
		{"openapi-property-casing", field, "taskName: {}", "task_name: {}", "Task.taskName", 6},
		{"convention-continuation-fields", field, "has_more: {}", "next_cursor: {type: string}", "Task.has_more", 6},
		{"convention-instant-fields", field, "mtime: {}", "modified_at: {type: string, format: date-time}", "Task.mtime", 6},
		{"convention-duration-fields", field, "age_sec: {}", "age_ms: {type: integer}", "Task.age_sec", 6},
		{"convention-money-fields", field, "cost_usd: {}", "cost_nano_usd: {type: integer}", "Task.cost_usd", 6},
		{"convention-identifier-formats", field, "user_id: {type: string}", "user_id: {type: string, format: uuid}", "Task.user_id", 6},
		{"convention-canceled-spelling", field, "cancelled: {}", "canceled: {}", "Task.cancelled", 6},
		{"convention-identity-names", op, "parameters: [{in: query, name: job_id}]", "parameters: [{in: query, name: worker_id}]", "readTasks", 4},
		{"convention-status-codes", op, "responses: {'201': {}}", "responses: {'200': {}}", "readTasks", 4},
		{"convention-declared-errors", op, "requestBody: {}", "requestBody: {}, responses: {'415': {}}", "readTasks", 4},
		{"convention-list-envelope", op, "responses: {'200': {content: {application/json: {schema: {type: array}}}}}", "responses: {'200': {content: {application/json: {schema: {type: object}}}}}", "readTasks", 4},
		{"convention-pagination-parameters", op, "parameters: [{in: query, name: page}]", "parameters: [{in: query, name: cursor}]", "readTasks", 4},
		{"convention-operation-verbs", strings.Replace(op, "readTasks, $", "$", 1), "createTask", "getTask", "createTask", 4},
		{"convention-no-toggle-subresources", header + "paths:\n  /v1/tasks/$:\n    patch: {operationId: updateTask}\n", "enabled", "configuration", "updateTask", 4},
		{"convention-put-replaces-whole-document", strings.Replace(write, "post:", "put:", 1), "properties: {flag: {}}", "properties: {flag: {}}, required: [flag]", "saveTasks", 4},
		{"convention-patch-merges", strings.Replace(write, "post:", "patch:", 1), "required: [flag]", "required: [expected_revision]", "saveTasks.flag", 4},
		{"convention-body-carries-no-project-scope", strings.Replace(write, "/v1/tasks", "/v1/projects/{id}", 1), "properties: {project_id: {}}", "properties: {flag: {}}", "saveTasks", 4},
		{"convention-closed-request-schemas", write, "additionalProperties: true", "additionalProperties: false", "saveTasks", 4},
		{"convention-reachable-components", header + "paths: {/v1/tasks: {get: {}}}\ncomponents:\n  schemas:\n    $: {type: object}\n", "Unused", "EventEnvelope", "Unused", 5},
	} {
		var files map[string]string
		switch row.name {
		case "convention-identity-names":
			files = events
		case "convention-reachable-components":
			files = map[string]string{
				"docs/openapi/vocab/EventTopic.yaml":                                "values: []\n",
				"lycaon/config/packs/painted-wolf/platform/tools/schemas/task.yaml": "schema: {}\n",
			}
		}
		pairs = append(pairs, inputPair{
			name: row.name, files: files, input: spec,
			valid:   strings.Replace(row.source, "$", row.good, 1),
			invalid: strings.Replace(row.source, "$", row.bad, 1),
			sites:   []invariants.Finding{{File: spec, Line: row.line, Key: row.key}},
		})
	}
	checkInputs(t, specsync.Family, pairs)
}

func TestFragmentInputs(t *testing.T) {
	const root = "docs/openapi/root.yaml"
	const fragment = "docs/openapi/types.yaml"
	const link = "schema: {$ref: 'types.yaml#/components/schemas/Task'}\n"
	const types = "components:\n  schemas:\n    Task: {type: object}\n"
	checkInputs(t, specsync.Family, []inputPair{
		{
			name: "openapi-sources-have-no-orphan-definitions", input: fragment,
			files: map[string]string{root: link}, valid: types, invalid: types + "    Other: {type: object}\n",
			sites: []invariants.Finding{{File: fragment, Line: 4, Key: "/components/schemas/Other"}},
		},
		{
			name: "openapi-source-refs-resolve", input: root,
			files: map[string]string{fragment: types}, valid: link, invalid: "schema: {$ref: 'types.yaml#/missing'}\n",
			sites: []invariants.Finding{{File: root, Line: 1, Key: "$ref:types.yaml#/missing"}},
		},
		{
			name: "openapi-source-fragments-are-live", input: root,
			files: map[string]string{fragment: types}, valid: link, invalid: "schema: {}\n",
			sites: []invariants.Finding{{File: fragment, Line: 1, Key: "types.yaml"}},
		},
	})
}
