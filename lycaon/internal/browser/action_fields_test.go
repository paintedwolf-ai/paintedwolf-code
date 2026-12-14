package browser

import (
	"errors"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestValidateActionsNamesFieldsAStepDoesNotRead(t *testing.T) {
	cases := []struct {
		name   string
		act    CaptureAction
		unused string
	}{
		{"click offset", CaptureAction{Type: "click", ActionLocator: ActionLocator{Selector: "#b"}, By: &ActionOffset{X: 1}}, "by"},
		{"hover value", CaptureAction{Type: "hover", ActionLocator: ActionLocator{Selector: "#b"}, Value: "x"}, "value"},
		{"press target", CaptureAction{Type: "press", Key: "Enter", ActionLocator: ActionLocator{Selector: "#b"}}, "selector"},
		{"fill drop target", CaptureAction{Type: "fill", ActionLocator: ActionLocator{Label: "Name"}, Value: "a", To: &ActionLocator{Selector: "#c"}}, "to"},
		{"click gone", CaptureAction{Type: "click", ActionLocator: ActionLocator{Selector: "#b"}, Gone: true}, "gone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateActions([]CaptureAction{tc.act})
			var rej *browserengine.RejectError
			if !errors.As(err, &rej) || rej.Code != policycode.CaptureActionFieldsUnused || rej.Data["unused_fields"] != tc.unused {
				t.Fatalf("validate = %v", err)
			}
		})
	}
}

func TestValidateActionsAcceptsEachStepsOwnFields(t *testing.T) {
	err := validateActions([]CaptureAction{
		{Type: "click", ActionLocator: ActionLocator{Role: "button", Label: "Go"}, Button: "right", Count: 2, Modifiers: []string{"Shift"}, Wait: "idle"},
		{Type: "drag", ActionLocator: ActionLocator{Selector: "#a"}, By: &ActionOffset{Y: 40}, HoldMS: 100},
		{Type: "scroll", By: &ActionOffset{Y: 300}},
		{Type: "type", Value: "hello"},
		{Type: "press", Key: "Mod+K"},
		{Type: "wait_for", ActionLocator: ActionLocator{Text: "Saved"}},
		{Type: "wait_for", ActionLocator: ActionLocator{Selector: "#toast"}, Gone: true},
		{Type: "wait"},
	})
	if err != nil {
		t.Fatalf("validate = %v", err)
	}
}

func TestValidateActionsKeepsTheStepBound(t *testing.T) {
	err := validateActions(make([]CaptureAction, MaxCaptureActions+1))
	var rej *browserengine.RejectError
	if !errors.As(err, &rej) || rej.Code != policycode.CaptureActionsBounds {
		t.Fatalf("validate = %v", err)
	}
}

// The step kinds the tool schemas offer are exactly the declared step kinds.
func TestStepKindsAreTheSchemaStepKinds(t *testing.T) {
	offered := map[string]bool{}
	for _, schema := range []string{"page_act.yaml", "capture_page.yaml"} {
		raw, err := config.ReadEmbedded(config.ToolSchemasDir.Join(schema))
		testutil.FailErr(t, "config.ReadEmbedded failed", err)
		var doc any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			testutil.FailErr(t, "unmarshal YAML document", err)
		}
		kinds := schemaStepKinds(doc)
		if len(kinds) == 0 {
			t.Fatalf("%s offers no step kinds", schema)
		}
		for _, kind := range kinds {
			if _, declared := stepKinds[kind]; !declared {
				t.Fatalf("%s offers undeclared step kind %q", schema, kind)
			}
			offered[kind] = true
		}
	}
	for kind := range stepKinds {
		if !offered[kind] {
			t.Fatalf("declared step kind %q is offered by no tool schema", kind)
		}
	}
}

// schemaStepKinds returns the enum of the actions[].type property.
func schemaStepKinds(node any) []string {
	switch v := node.(type) {
	case map[string]any:
		if actions, ok := v["actions"].(map[string]any); ok {
			items, _ := actions["items"].(map[string]any)
			props, _ := items["properties"].(map[string]any)
			typ, _ := props["type"].(map[string]any)
			var out []string
			for _, kind := range typ["enum"].([]any) {
				out = append(out, kind.(string))
			}
			return out
		}
		for _, child := range v {
			if kinds := schemaStepKinds(child); kinds != nil {
				return kinds
			}
		}
	case []any:
		for _, child := range v {
			if kinds := schemaStepKinds(child); kinds != nil {
				return kinds
			}
		}
	}
	return nil
}
