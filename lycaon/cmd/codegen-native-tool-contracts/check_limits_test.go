package main

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// A text of a check that the schema leaves without a limit is refused, so the
// model is never held to one that it was not shown.
func TestEveryTextOfACheckStatesItsLimit(t *testing.T) {
	texts := 0
	var each func(node map[string]any, visit func(prop map[string]any))
	each = func(node map[string]any, visit func(prop map[string]any)) {
		props, _ := node["properties"].(map[string]any)
		for _, raw := range props {
			prop, _ := raw.(map[string]any)
			if _, limited := prop["maxLength"]; limited {
				visit(prop)
			}
			each(prop, visit)
		}
	}
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load schemas", err)
	limits, err := checkLimits(schemas)
	testutil.FailErr(t, "read the shipped limits", err)
	props, _ := schemas.Tools[toolcontract.ToolUpdateProgress].Schema["properties"].(map[string]any)
	objective, _ := props[checkLimitsProperty].(map[string]any)
	each(objective, func(prop map[string]any) {
		texts++
		limit := prop["maxLength"]
		delete(prop, "maxLength")
		if _, err := checkLimits(schemas); err == nil {
			t.Errorf("%v has no limit and is accepted", prop["description"])
		}
		prop["maxLength"] = limit
	})
	if texts == 0 || texts != len(limits) {
		t.Errorf("%d texts state a limit, %d were read", texts, len(limits))
	}
}
