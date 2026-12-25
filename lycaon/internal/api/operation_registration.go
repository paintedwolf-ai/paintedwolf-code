package api

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/workcount"
)

func registerRootOperation(r chi.Router, operation generatedOperation, handler http.HandlerFunc) {
	refuseSecondRoute(r, operation, operation.Path)
	r.Method(operation.Method, operation.Path, handler)
}

func (s *Server) registerV1Operation(r chi.Router, operation generatedOperation, handler http.HandlerFunc) {
	if !strings.HasPrefix(operation.Path, "/v1/") {
		panic("v1 operation path must start with /v1/")
	}
	served := s.authorizeOperation(operation, s.rateLimitOperation(operation, s.recordPersonAction(operation, handler)).ServeHTTP)
	pattern := strings.TrimPrefix(operation.Path, "/v1")
	refuseSecondRoute(r, operation, pattern)
	r.Method(operation.Method, pattern, countOperation(operation, served))
}

var routeParameter = regexp.MustCompile(`\{[^}]*\}`)

// refuseSecondRoute stops a second handler for one route, which the router
// would serve instead of the first. Parameter names do not tell routes apart.
func refuseSecondRoute(r chi.Router, operation generatedOperation, pattern string) {
	served := r.Find(chi.NewRouteContext(), operation.Method, pattern)
	if routeParameter.ReplaceAllString(served, "{}") == routeParameter.ReplaceAllString(pattern, "{}") {
		panic(fmt.Sprintf("%s: %s %s is already registered; give each operation one route", operation.ID, operation.Method, served))
	}
}

// Requests each non-streaming v1 operation's route matched and answered, and
// event streams each streaming operation opened and closed. A request is
// answered when its handler returns; a stream stays open until its client
// leaves, so it is counted apart. Waits and polls under a request count toward
// its operation ID.
var (
	apiRequests          = workcount.For("api_requests")
	apiRequestsCompleted = workcount.For("api_requests_completed")
	apiStreamsOpened     = workcount.For("api_streams_opened")
	apiStreamsClosed     = workcount.For("api_streams_closed")
)

func countOperation(operation generatedOperation, served http.HandlerFunc) http.HandlerFunc {
	started, finished := apiRequests, apiRequestsCompleted
	if operation.Streams {
		started, finished = apiStreamsOpened, apiStreamsClosed
	}
	return func(w http.ResponseWriter, req *http.Request) {
		started.Inc(operation.ID)
		defer finished.Inc(operation.ID)
		served(w, req.WithContext(workcount.Operation(req.Context(), operation.ID)))
	}
}
