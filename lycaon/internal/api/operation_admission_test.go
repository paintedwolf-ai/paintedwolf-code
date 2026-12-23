package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/time/rate"
)

func TestHostAdmissionFollowsBundledOperations(t *testing.T) {
	s := NewServer(requiredTestDeps(t, Dependencies{}), nil, TestAPIToken)
	byClass := map[operationRateLimit]*rate.Limiter{
		rateLimitSessions: s.rateLimits.sessions,
		rateLimitPrompts:  s.rateLimits.prompts,
		rateLimitSource:   s.rateLimits.source,
		rateLimitEditor:   s.rateLimits.editor,
		rateLimitPresence: s.rateLimits.presence,
		rateLimitExempt:   nil,
	}
	generated := map[string]generatedOperation{}
	for _, op := range allGeneratedOperations {
		generated[op.ID] = op
	}
	if len(generated) == 0 || len(generated) != len(allGeneratedOperations) {
		t.Fatal("expected distinct generated operations")
	}
	seen := map[operationRateLimit]bool{}
	bounded := 0
	for path, raw := range capturePaths(loadCaptureOpenAPI(t)) {
		item, _ := raw.(map[string]any)
		for verb, entry := range item {
			source, _ := entry.(map[string]any)
			id, _ := source["operationId"].(string)
			if id == "" {
				continue
			}
			method := strings.ToUpper(verb)
			op, ok := generated[id]
			if !ok || op.Path != path || op.Method != method {
				t.Fatalf("missing or mismatched operation %s %s (%s)", method, path, id)
			}
			delete(generated, id)
			limit, _ := source["x-rate-limit"].(string)
			class := operationRateLimit(limit)
			seen[class] = true
			want, declared := byClass[class]
			if !declared {
				if class != "" {
					t.Fatalf("%s: unknown rate class %q", id, class)
				}
				switch method {
				case http.MethodGet, http.MethodHead, http.MethodOptions:
					want = nil
				default:
					want = s.rateLimits.writes
				}
			}
			if op.RateLimit != class || s.operationLimiter(op) != want {
				t.Errorf("%s: limiter does not match its declaration %q", id, class)
			}

			control, _ := source["x-control-read"].(string)
			checkControlAdmission(t, s, op, control)
			if control == "bounded" {
				bounded++
			}
		}
	}
	for class := range byClass {
		if !seen[class] {
			t.Errorf("no operation reached limiter %q", class)
		}
	}
	if len(generated) != 0 || bounded == 0 || len(boundedControlReadPaths) != bounded {
		t.Fatalf("%d operations unmatched, %d bounded routes for %d declarations", len(generated), len(boundedControlReadPaths), bounded)
	}
}

func checkControlAdmission(t *testing.T, s *Server, op generatedOperation, control string) {
	t.Helper()
	if control != "" && (control != "bounded" || op.Method != http.MethodGet) {
		t.Fatalf("%s: invalid control read %q on %s", op.ID, control, op.Method)
	}
	target := op.Path
	for _, param := range op.Params {
		target = strings.ReplaceAll(target, "{"+param+"}", "sample")
	}
	request := httptest.NewRequest(op.Method, target, nil)
	if op.BoundedControlRead != (control == "bounded") || s.boundedControlRead(request) != op.BoundedControlRead {
		t.Errorf("%s: bounded read admission differs from the bundle", op.ID)
	}
	if op.BoundedControlRead {
		request.Method = http.MethodHead
		if s.boundedControlRead(request) {
			t.Errorf("%s: HEAD inherited GET admission", op.ID)
		}
	}
}
