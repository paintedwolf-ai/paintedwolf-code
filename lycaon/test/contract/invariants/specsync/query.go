package specsync

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var queryRules = []invariants.Invariant{
	{Name: "query-parameters-follow-conventions", Claim: "Route parameters respect project and session scoping.", Anchors: []invariants.Anchor{openAPI}, Check: queryParametersFollowConventions},
	{Name: "search-endpoints-take-q", Claim: "Every GET operation that searches takes its search text as q, and no operation uses another name for it.", Anchors: []invariants.Anchor{openAPI}, Check: searchEndpointsTakeQ},
}

const (
	projectQuery = "project_id"
	sessionQuery = "session_id"
	costPath     = "/v1/cost/summary"
)

// projectScopedPaths list a project through a required project_id query.
var projectScopedPaths = map[string]bool{"/v1/workers": true, "/v1/events": true}

// sessionRequiredQueryPaths require session_id as a query parameter.
var sessionRequiredQueryPaths = map[string]bool{"/v1/workers": true}

func routeQueries(r *invariants.Run) []wirespec.RouteQuery {
	routes, err := spec(r).RouteQueries()
	must(r, "decode query parameters", err)
	return routes
}

func queryParametersFollowConventions(r *invariants.Run) {
	for _, route := range routeQueries(r) {
		if route.Method != "GET" {
			continue
		}
		for _, name := range route.QueryParams {
			if _, forbidden := wirespec.ForbiddenOpenAPIQueryNames[name]; forbidden {
				r.ReportInput(routeSite(r, route.Path, strings.ToLower(route.Method)), "%s takes query parameter %q; use %s or %s", route.Path, name, projectQuery, sessionQuery)
			}
		}
		if projectScopedPaths[route.Path] {
			if !slices.Contains(route.RequiredQueryParams, projectQuery) {
				r.ReportInput(routeSite(r, route.Path, strings.ToLower(route.Method)), "%s must declare required query parameter %s, got required=%v all=%v", route.Path, projectQuery, route.RequiredQueryParams, route.QueryParams)
			}
			for _, name := range route.QueryParams {
				if strings.HasPrefix(name, "project") && name != projectQuery {
					r.ReportInput(routeSite(r, route.Path, strings.ToLower(route.Method)), "%s takes project-related query parameter %q", route.Path, name)
				}
			}
		}
		if sessionRequiredQueryPaths[route.Path] && !slices.Contains(route.RequiredQueryParams, sessionQuery) {
			r.ReportInput(routeSite(r, route.Path, strings.ToLower(route.Method)), "%s must declare required query parameter %s, got required=%v all=%v", route.Path, sessionQuery, route.RequiredQueryParams, route.QueryParams)
		}
		if route.Path == costPath && (!slices.Contains(route.QueryParams, sessionQuery) || !slices.Contains(route.QueryParams, projectQuery)) {
			r.ReportInput(routeSite(r, route.Path, strings.ToLower(route.Method)), "%s must accept %s and %s, got %v", costPath, sessionQuery, projectQuery, route.QueryParams)
		}
	}
}

func searchEndpointsTakeQ(r *invariants.Run) {
	searches := 0
	for _, route := range routeQueries(r) {
		if route.Method != "GET" {
			continue
		}
		site := routeSite(r, route.Path, strings.ToLower(route.Method))
		if strings.HasPrefix(route.OperationID, "search") {
			searches++
			if !slices.Contains(route.QueryParams, "q") {
				r.ReportInput(site, "%s must take its search text as q, got %v", route.OperationID, route.QueryParams)
			}
		}
		for _, alias := range []string{"query", "search", "term"} {
			if slices.Contains(route.QueryParams, alias) {
				r.ReportInput(site, "%s takes query parameter %q; the search text is q", route.OperationID, alias)
			}
		}
	}
	r.Expect(searches, "operations that search")
}
