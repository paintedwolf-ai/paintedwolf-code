package specsync

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

// lycaonHandlers is the handler layer of the lycaon module.
var lycaonHandlers = handlerErrorTree{
	scope:     []string{lycaonModule + "/internal/", lycaonModule + "/pkg/"},
	httpLayer: lycaonModule + "/internal/api",
	register: map[string]bool{
		"(*" + lycaonModule + "/internal/api.Server).registerV1Operation": true,
		lycaonModule + "/internal/api.registerRootOperation":              true,
	},
	codeType:  lycaonModule + "/pkg/api.ApiErrorCode",
	errorBody: lycaonModule + "/pkg/api.ErrorResponse",
}

const (
	lycaonModule   = "github.com/lycaon/lycaon"
	userNoticesDir = "lycaon/config/packs/painted-wolf/platform/host/user-notices"
)

var handlerErrorRules = []invariants.Invariant{{
	Name:    "handlers-emit-only-declared-errors",
	Claim:   "Handler errors and details match operation declarations and notice contexts.",
	Anchors: []invariants.Anchor{openAPI, routeDoor, invariants.Dir(userNoticesDir)},
	Check:   handlersEmitOnlyDeclaredErrors,
}}

// handlerScan resolves registered handler error codes and detail emissions
// once per corpus, releasing the temporary SSA program immediately afterward.
func handlerScan(r *invariants.Run, tree handlerErrorTree) ([]*handlerErrors, detailEmissions, map[string]bool) {
	type scan struct {
		handlers     []*handlerErrors
		details      detailEmissions
		guardedCodes map[string]bool
		problems     []handlerIssue
	}
	s := invariants.Part(r.Corpus, "handler errors", func() (scan, error) {
		prog := tree.load(r.Types(), r.Go().ModuleDir)
		prog.analyzeFallbacks(r.Types(), vocabularyStatus)
		handlers, problems := prog.scan()
		details := prog.detailsOf(handlers)
		for _, h := range handlers {
			h.roots = nil
		}
		return scan{handlers: handlers, details: details, guardedCodes: prog.sentinels.guardedCodes, problems: problems}, nil
	})
	for _, problem := range s.problems {
		r.ReportAt(problem.pos, invariants.ID{Call: "check", Finding: "violation", Key: problem.key}, "registration: %s", problem.message)
	}
	return s.handlers, s.details, s.guardedCodes
}

// Each code a handler can answer has a status its operation declares, and
// each details key it answers with is declared by the code's notice.
func handlersEmitOnlyDeclaredErrors(r *invariants.Run) {
	handlers, emitted, guardedCodes := handlerScan(r, lycaonHandlers)
	r.Expect(len(handlers), "registered handlers")
	operations := operationsByVariable(r)
	declared := map[string][]string{}
	declaredCodes := map[string]map[string][]string{}
	for _, route := range specRoutes(r) {
		declared[route.OperationID] = route.DocumentedStatuses
		declaredCodes[route.OperationID] = route.DocumentedErrorCodes
	}
	unresolved := map[handlerIssue][]string{}
	for _, h := range handlers {
		id := operations[h.operation].OperationID
		if id == "" {
			r.ReportAt(h.site, invariants.ID{Call: "check", Finding: "violation", Key: h.operation}, "%s: registered with no generated operation", h.operation)
			continue
		}
		for site := range h.unresolved {
			unresolved[site] = append(unresolved[site], id)
		}
		for _, message := range undeclaredErrorViolationsWithCodes(id, h, declared[id], declaredCodes[id], guardedCodes, vocabularyStatus) {
			r.ReportAt(h.site, invariants.ID{Call: "check", Finding: "violation", Key: id}, "%s", message)
		}
	}
	for site, ids := range unresolved {
		r.ReportAt(site.pos, invariants.ID{Call: "check", Finding: "violation", Key: "code:" + site.key}, "%s: error code at %s does not resolve to a vocabulary constant (%d operations)", ids[0], site.message, len(ids))
	}
	cfg, err := usernotice.LoadNoticeDir(r.Path(userNoticesDir))
	must(r, "load the platform notice catalog", err)
	for _, issue := range undeclaredDetailViolations(emitted, noticeContextSchema(cfg)) {
		r.ReportAt(issue.pos, invariants.ID{Call: "check", Finding: "violation", Key: issue.key}, "%s", issue.message)
	}
	checkUnansweredContext(r, emitted, cfg)
}

// checkUnansweredContext reports each render variable an HTTP-only notice
// declares that no handler answers its code with: handler details are that
// notice's only producer.
func checkUnansweredContext(r *invariants.Run, emitted detailEmissions, cfg *usernotice.Config) {
	schema := noticeContextSchema(cfg)
	for code, entry := range cfg.UserNotices {
		if len(entry.Surfaces) != 1 || !entry.HasSurface("http") {
			continue
		}
		keys, _ := schema(code)
		for key := range keys {
			if !emitted.keys[code][key].IsValid() {
				site := catalogload.NoticeSite(r, code)
				site.Key = code + "." + key
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: context_schema key %s is never answered in details", code, key)
			}
		}
	}
}

// noticeContextSchema answers the render variables a code's notice declares.
func noticeContextSchema(cfg *usernotice.Config) func(string) (map[string]bool, bool) {
	return func(code string) (map[string]bool, bool) {
		notice, ok := cfg.UserNotices[code]
		if !ok {
			return nil, false
		}
		out := map[string]bool{}
		for _, group := range []string{"required", "optional"} {
			list, _ := notice.ContextSchema[group].([]any)
			for _, item := range list {
				if name, ok := item.(string); ok {
					out[strings.TrimSpace(name)] = true
				}
			}
		}
		return out, true
	}
}

// vocabularyStatus is the one status the vocabulary declares for code, or 0
// when code is not in the vocabulary.
func vocabularyStatus(code string) int {
	if !slices.Contains(wire.AllApiErrorCodeValues(), wire.ApiErrorCode(code)) {
		return 0
	}
	return wire.ApiErrorCode(code).HTTPStatus()
}

// undeclaredErrorViolations reports each code whose status the operation does
// not declare. `default` covers only 500, the failure no request causes.
func undeclaredErrorViolations(id string, h *handlerErrors, statuses []string, status func(string) int) []string {
	return undeclaredErrorViolationsWithCodes(id, h, statuses, nil, nil, status)
}

func undeclaredErrorViolationsWithCodes(
	id string,
	h *handlerErrors,
	statuses []string,
	documentedCodes map[string][]string,
	guardedCodes map[string]bool,
	status func(string) int,
) []string {
	declared := map[int]bool{}
	for _, key := range statuses {
		if key == "default" {
			declared[http.StatusInternalServerError] = true
			continue
		}
		if n, err := strconv.Atoi(key); err == nil {
			declared[n] = true
		}
	}
	var out []string
	for code := range h.codes {
		switch s := status(code); {
		case s == 0:
			out = append(out, fmt.Sprintf("%s: %s emits %s, which is not in the ApiErrorCode vocabulary", id, h.handler, code))
		case !declared[s]:
			out = append(out, fmt.Sprintf("%s: %s emits %s (%d) but declares %s", id, h.handler, code, s, strings.Join(sortedStatuses(statuses), " ")))
		default:
			if guardedCodes[code] && !slices.Contains(documentedCodes[strconv.Itoa(s)], code) {
				out = append(out, fmt.Sprintf("%s: %s emits %s (%d) but %d x-error-codes does not declare %s", id, h.handler, code, s, s, code))
			}
		}
	}
	return out
}

func sortedStatuses(statuses []string) []string {
	out := append([]string(nil), statuses...)
	sort.Strings(out)
	return out
}
