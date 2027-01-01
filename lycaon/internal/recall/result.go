package recall

import "github.com/lycaon/lycaon/pkg/api"

// Result is what one recall call states. An empty Hits list means whatever
// Resolution says it means.
type Result struct {
	History    *HistoryPage `json:"history,omitempty"`
	Resolution Resolution   `json:"resolution"`
	// ScopeStated echoes the reach the host actually applied.
	ScopeStated string `json:"scope_stated"`
	// QueryStated echoes the compiler's reading of the query.
	QueryStated string `json:"query_stated,omitempty"`
	Count       Count  `json:"count"`
	// Removed counts tombstoned rows the query touched: part of the answer is
	// gone rather than absent.
	Removed int   `json:"removed,omitempty"`
	Hits    []Hit `json:"hits,omitempty"`
	// UnknownWorkers are the names an unknown_worker query used. Workers are some
	// of the scope's workers, newest first, and WorkersOmitted counts the rest.
	UnknownWorkers []UnknownWorker `json:"unknown_workers,omitempty"`
	Workers        []string        `json:"workers,omitempty"`
	WorkersOmitted int             `json:"workers_omitted,omitempty"`
	// Facets map the scope when a query is too broad to answer with bodies.
	Facets *Facets `json:"facets,omitempty"`
	// Truncated is set when the answer hit a display bound.
	Truncated bool `json:"truncated,omitempty"`
	// Issues names executor failures. Present only with a degraded resolution.
	Issues []string `json:"issues,omitempty"`
	// NextAction names a reachable exit when the answer was not what the caller
	// wanted. The tool renders it from the facts above.
	NextAction  string               `json:"next_action,omitempty"`
	Receipt     Receipt              `json:"receipt"`
	NextRequest *HistoryContinuation `json:"next_request,omitempty"`
}

// OpenFacts states what a search answer leaves open. A degraded answer with
// hits lacks bodies; one without hits comes from an index that failed.
func (r *Result) OpenFacts() map[string]any {
	unknown := make([]map[string]any, len(r.UnknownWorkers))
	for i, u := range r.UnknownWorkers {
		unknown[i] = map[string]any{"field": u.Field, "name": u.Name}
	}
	return map[string]any{
		"resolution":      string(r.Resolution),
		"bodies_missing":  r.Resolution == ResolutionExecutorDegraded && len(r.Hits) > 0,
		"truncated":       r.Truncated,
		"removed":         r.Removed,
		"unknown_workers": unknown,
		"workers":         r.Workers,
		"workers_omitted": r.WorkersOmitted,
	}
}

// Count carries an explicit relation so a capped generation is not presented as
// an exact total.
type Count struct {
	Value    int    `json:"value"`
	Relation string `json:"relation"`
}

const (
	// RelationExact — Value is the whole answer.
	RelationExact = "exact"
	// RelationAtLeast — Value is a lower bound; the generation was capped.
	RelationAtLeast = "at_least"
)

// Hit is one recalled observation.
type Hit struct {
	sourceMessageID string
	Record          *HistoryRequest    `json:"record_request,omitempty"`
	SourceContext   *api.SourceContext `json:"-"`
	// Handle addresses the observation in the producing session's ledger.
	Handle string `json:"handle,omitempty"`
	// HitID is stable row identity across calls.
	HitID string `json:"hit_id"`
	Kind  string `json:"kind"`
	Tool  string `json:"tool,omitempty"`
	// SessionID, Worker, and AgentType attribute the row to the worker that observed it.
	SessionID string `json:"session_id,omitempty"`
	Worker    string `json:"worker,omitempty"`
	AgentType string `json:"agent_type,omitempty"`
	LegID     string `json:"leg_id,omitempty"`
	// Mine marks rows this caller observed itself.
	Mine     bool     `json:"mine,omitempty"`
	TS       string   `json:"observed_at,omitempty"`
	Path     string   `json:"path,omitempty"`
	Line     int      `json:"line,omitempty"`
	EndLine  int      `json:"end_line,omitempty"`
	URL      string   `json:"url,omitempty"`
	Currency Currency `json:"currency,omitempty"`
	Snippet  string   `json:"snippet,omitempty"`
	// Body is the recorded observation, inlined on narrow answers.
	Body          []string `json:"body,omitempty"`
	BodyTruncated bool     `json:"body_truncated,omitempty"`
	// Untrusted marks external content and survives retrieval.
	Untrusted bool   `json:"untrusted,omitempty"`
	Trust     string `json:"trust,omitempty"`
	Verified  *bool  `json:"verified,omitempty"`
}

// Facets are counted dimensions over the answered generation.
type Facets struct {
	ByWorker map[string]int `json:"by_worker,omitempty"`
	ByAgent  map[string]int `json:"by_agent,omitempty"`
	ByLeg    map[string]int `json:"by_leg,omitempty"`
	ByKind   map[string]int `json:"by_kind,omitempty"`
	ByTool   map[string]int `json:"by_tool,omitempty"`
	// Exhaustive is false when facets were counted over a truncated generation.
	Exhaustive bool `json:"exhaustive"`
}

// Receipt is the survey receipt the prompt loop reads to track fruitless
// searching.
type Receipt struct {
	Tool          string `json:"tool"`
	PathsTouched  int    `json:"paths_touched"`
	BytesReturned int    `json:"bytes_returned"`
	Truncated     bool   `json:"truncated"`
	ScopeHash     string `json:"scope_hash"`
}
