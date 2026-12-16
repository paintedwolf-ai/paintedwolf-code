package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestOperationAdmissionCoversDeclaredClassesAndRejectsInvalidExtensions(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "openapi.yaml"))
	testutil.FailErr(t, "read OpenAPI bundle", err)
	var spec document
	testutil.FailErr(t, "parse OpenAPI bundle", yaml.Unmarshal(raw, &spec))
	operations, err := loadOperations(spec)
	testutil.FailErr(t, "load operations", err)

	seen := map[string]bool{}
	// HEAD and OPTIONS are supported even when the bundle declares no routes for them.
	methods := map[string]string{http.MethodHead: "", http.MethodOptions: ""}
	for _, op := range operations {
		seen[op.RateLimit] = true
		node := spec.Paths[op.Path][strings.ToLower(op.Method)]
		var source operationSpec
		testutil.FailErr(t, "decode operation", node.Decode(&source))
		methods[op.Method] = source.PersonAction
	}
	if len(rateLimitClasses) == 0 || !seen[""] {
		t.Fatal("expected both class-specific and default admission")
	}
	for _, class := range rateLimitClasses {
		if !seen[class] {
			t.Errorf("rate limit class %q has no operation", class)
		}
	}

	for method, person := range methods {
		t.Run(method, func(t *testing.T) {
			load := func(limit, control string) error {
				t.Helper()
				var node yaml.Node
				testutil.FailErr(t, "encode admission fixture", node.Encode(operationSpec{
					OperationID: "probe", PersonAction: person, RateLimit: limit, ControlRead: control,
				}))
				_, err := loadOperations(document{Paths: map[string]map[string]yaml.Node{"/probe": {method: node}}})
				return err
			}
			testutil.FailErr(t, "load method default", load("", ""))
			if load("unknown_class", "") == nil || load("", "unbounded") == nil {
				t.Error("unknown admission extension accepted")
			}
			if err := load("", "bounded"); (err == nil) != (method == http.MethodGet) {
				t.Errorf("bounded control read on %s: %v", method, err)
			}
		})
	}
}
