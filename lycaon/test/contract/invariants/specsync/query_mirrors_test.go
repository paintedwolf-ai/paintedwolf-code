package specsync

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
)

func TestRouteQueriesPreserveRequiredAcrossRefs(t *testing.T) {
	const raw = `openapi: 3.1.0
paths:
  /v1/workers:
    get:
      operationId: listWorkers
      parameters:
        - $ref: '#/components/parameters/ProjectIDQuery'
        - name: cursor
          in: query
          required: false
  /v1/events:
    get:
      operationId: subscribeEvents
      parameters:
        - $ref: '#/components/parameters/EventsProjectIDQuery'
components:
  parameters:
    ProjectIDQuery:
      name: project_id
      in: query
      required: true
    EventsProjectIDQuery:
      name: project_id
      in: query
      required: false
`
	s, err := wirespec.ParseSpec([]byte(raw))
	if err != nil {
		t.Fatalf("ParseSpec: %v", err)
	}
	routes, err := s.RouteQueries()
	if err != nil {
		t.Fatalf("RouteQueries: %v", err)
	}
	byPath := map[string]wirespec.RouteQuery{}
	for _, rt := range routes {
		byPath[rt.Path] = rt
	}
	if !slices.Contains(byPath["/v1/workers"].RequiredQueryParams, "project_id") {
		t.Fatalf("/v1/workers lost required project_id across $ref: %+v", byPath["/v1/workers"])
	}
	if slices.Contains(byPath["/v1/events"].RequiredQueryParams, "project_id") {
		t.Fatalf("/v1/events unexpectedly marked optional project_id as required: %+v", byPath["/v1/events"])
	}
}

func TestDenTypesSchemaAndAliasesDetectsMismatchAndMissing(t *testing.T) {
	const sample = `export interface components {
    schemas: {
        Alpha: { id: string };
        Beta: { id: string };
    };
    parameters: {
        Ignored: string;
    };
}
export type Alpha = components["schemas"]["Alpha"];
export type Beta = components["schemas"]["Alpha"];
`
	schemas, aliases, _ := denTypesSchemaAndAliases(sample)
	if !slices.Equal(schemas, []string{"Alpha", "Beta"}) {
		t.Fatalf("schemas = %v, want [Alpha Beta]", schemas)
	}
	if len(aliases) != 2 || aliases[0] != [2]string{"Alpha", "Alpha"} || aliases[1] != [2]string{"Beta", "Alpha"} {
		t.Fatalf("aliases = %v, want [[Alpha Alpha] [Beta Alpha]]", aliases)
	}
}
