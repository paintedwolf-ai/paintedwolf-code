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

// projectScopedPaths lists GET endpoints scoped by project_id, with true where
// project_id must be marked required in OpenAPI.
var projectScopedPaths = map[string]bool{
	"/v1/workers": true,
	"/v1/events":  false,
}

// namedSearches lists operations that search although neither their operation ID nor path says so.
var namedSearches = map[string]bool{"getProjectCostReport": true}

func routeQueries(r *invariants.Run) []wirespec.RouteQuery {
	routes, err := spec(r).RouteQueries()
	must(r, "decode query parameters", err)
	return routes
}

func queryParametersFollowConventions(r *invariants.Run) {
	for _, route := range routeQueries(r) {
		site := routeSite(r, route.Path, strings.ToLower(route.Method))
		for _, name := range route.QueryParams {
			if _, forbidden := wirespec.ForbiddenOpenAPIQueryNames[name]; forbidden {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key + ":" + name}, "%s %s takes query parameter %q; use %s or %s", route.Method, route.Path, name, projectQuery, sessionQuery)
			}
		}
		if route.Method != "GET" {
			continue
		}
		if mustRequire, scoped := projectScopedPaths[route.Path]; scoped {
			if !slices.Contains(route.QueryParams, projectQuery) {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s must declare query parameter %s, got %v", route.Path, projectQuery, route.QueryParams)
			} else if mustRequire && !slices.Contains(route.RequiredQueryParams, projectQuery) {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key + ":required"}, "%s must require query parameter %s, got required=%v", route.Path, projectQuery, route.RequiredQueryParams)
			}
			for _, name := range route.QueryParams {
				if strings.HasPrefix(name, "project") && name != projectQuery {
					r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key + ":" + name}, "%s takes project-related query parameter %q", route.Path, name)
				}
			}
		}
		if route.Path == costPath && (!slices.Contains(route.QueryParams, sessionQuery) || !slices.Contains(route.QueryParams, projectQuery)) {
			r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s must accept %s and %s, got %v", costPath, sessionQuery, projectQuery, route.QueryParams)
		}
	}
}

func searchEndpointsTakeQ(r *invariants.Run) {
	searches := 0
	for _, route := range routeQueries(r) {
		site := routeSite(r, route.Path, strings.ToLower(route.Method))
		if route.Method == "GET" && (strings.HasPrefix(strings.ToLower(route.OperationID), "search") || strings.HasSuffix(route.Path, "/search") || namedSearches[route.OperationID]) {
			searches++
			if !slices.Contains(route.QueryParams, "q") {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s must take its search text as q, got %v", route.OperationID, route.QueryParams)
			}
		}
		for _, alias := range []string{"query", "search", "term"} {
			if slices.Contains(route.QueryParams, alias) {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key + ":" + alias}, "%s takes query parameter %q; the search text is q", route.OperationID, alias)
			}
		}
	}
	r.Expect(searches, "operations that search")
}
