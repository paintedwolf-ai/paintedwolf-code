package catalogload

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestAPIErrorScannerIncludesNestedHandlers(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/pkg/api/api_error_code_ids.generated.go": "package api\nconst ApiErrorCodeRejected = \"rejected\"\n",
		"lycaon/pkg/api/notice_codes.generated.go":       "package api\nconst NoticeCodeStub = \"stub\"\n",
		"lycaon/internal/worker/failure.go":              "package worker\nfunc ExecuteFailureCode() string { return \"\" }\n",
		"lycaon/internal/api/httpio/response.go": `package httpio
func respond(s *Responder) {
	s.Error(nil, 400, "invalid_json", "diagnostic")
	s.ErrorContext(nil, 400, "context_rejected", nil, "diagnostic")
	s.ReasonError(nil, 400, "invalid_request", "diagnostic")
	s.Fail(nil, "body_too_large", "diagnostic")
	s.FailDetails(nil, "invalid_query", nil, "diagnostic")
}
`,
		"lycaon/internal/api/httpio/response_test.go": "package httpio\nfunc fixture(s *Responder) { s.Error(nil, 400, \"test_only\", \"fixture\") }\n",
	}
	var got *errorCodes
	probe := invariants.Invariant{
		Name:    "api-error-code-inventory-probe",
		Claim:   "API error code scanner collects emissions from nested responder packages and ignores test fixtures.",
		Anchors: []invariants.Anchor{invariants.Package("internal/api/httpio")},
		Check: func(r *invariants.Run) {
			got = errorCodeInventory(r)
		},
	}
	res := invariants.Evaluate(invariantstest.Fixture(t, files), probe)
	invariantstest.Expect(t, res, invariantstest.Passes, 0)
	if got == nil {
		t.Fatal("errorCodeInventory did not run")
	}
	for _, code := range []string{"invalid_json", "context_rejected", "invalid_request", "body_too_large", "invalid_query"} {
		if _, ok := got.handlers[code]; !ok {
			t.Errorf("nested responder emission missing: %s", code)
		}
	}
	if _, ok := got.handlers["test_only"]; ok {
		t.Fatal("scanner included a test fixture emission")
	}
}
