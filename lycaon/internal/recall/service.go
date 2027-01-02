// Package recall reads what a chat and its workers recorded as rows of the
// session records.
package recall

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// SnippetMaxChars bounds one snippet.
const SnippetMaxChars = 400

const historyText = `COALESCE(NULLIF(content,''),json_extract(NULLIF(tool_result_json,''),'$.content'),'')`

// historyReadable selects what this session showed its reader: the chat itself
// and the workers' reports delivered into it, which the chat shows as cards.
// The host's card of a worker is drawn for the person; its agent made no such
// call and has the report beside it.
const historyReadable = `(search_visible OR NULLIF(worker_summary_json,'') IS NOT NULL) AND kind != '` + string(api.MessageKindWorkerCard) + `'`

const historyCalls = `(SELECT json_group_array(json(json_remove(value,'$.extra_content','$.wire_id')))
  FROM json_each(COALESCE(NULLIF(tool_calls_json,''),'[]')))`

// Service reads the recorded messages and results.
type Service struct {
	db      db.ReadHandle
	router  *search.Router
	dataDir string
}

// NewService builds a store-only service. The nil code and symbol
// executors make a stray live-source leg a failure rather than an unrequested
// tree walk.
func NewService(database db.ReadHandle, dataDir string) *Service {
	return &Service{
		db:      database,
		router:  search.NewRouter(search.NewStoreExecutor(database), nil, nil),
		dataDir: dataDir,
	}
}

func compileContext(scope Scope) search.CompileContext {
	return search.CompileContext{
		OriginProjectID:  scope.ProjectID,
		ProjectScope:     scope.ProjectID,
		SessionScope:     scope.Sessions,
		RootSessionScope: scope.RootSession,
		StoreOnly:        true,
		WithoutKind:      api.MessageKindWorkerCard,
		Budget:           search.BudgetInteractive,
	}
}

func issueStrings(issues []search.Issue) []string {
	out := make([]string, 0, len(issues))
	for _, issue := range issues {
		if issue.Reason == search.IssueExecutorError {
			out = append(out, issue.Executor+": executor_error")
		}
	}
	return out
}

// isEarlierRecall matches the answers of the recall tool in older chats, which
// repeat what they found.
func isEarlierRecall(h search.Hit) bool {
	return strings.EqualFold(strings.TrimSpace(h.Tool), toolcontract.RecordedRecall) ||
		strings.EqualFold(strings.TrimSpace(h.Kind), toolcontract.RecordedRecall) ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Handle)), toolcontract.RecordedRecall+"#")
}

func parseEvidenceRecordSpan(raw string) (start, end int) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0
	}
	var payload struct {
		Ranges []evidence.LineRange `json:"ranges"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil || len(payload.Ranges) == 0 {
		return 0, 0
	}
	start = payload.Ranges[0].Start
	end = payload.Ranges[len(payload.Ranges)-1].End
	return start, end
}

func cleanPath(raw string) string {
	p := strings.TrimSpace(raw)
	for strings.HasPrefix(p, "./") {
		p = strings.TrimSpace(strings.TrimPrefix(p, "./"))
	}
	return p
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func clampChars(s string, max int) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) <= max {
		return s
	}
	return runeclamp.Clamp(s, max)
}
