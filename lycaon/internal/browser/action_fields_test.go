package browser

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/internal/toolschema"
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

func TestLocatorFieldsReachDriverAndActionTitle(t *testing.T) {
	t.Parallel()
	fields := reflect.TypeFor[ActionLocator]()
	values := map[string]any{}
	for i := range fields.NumField() {
		field := fields.Field(i)
		if !field.IsExported() {
			continue
		}
		key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if key == "-" {
			continue
		}
		if key == "" || values[key] != nil {
			t.Fatalf("missing or duplicate JSON key for %s", field.Name)
		}
		values[key] = "target-" + key
	}
	if len(values) == 0 || !slices.Equal(slices.Sorted(maps.Keys(values)), slices.Sorted(slices.Values(locatorFields))) {
		t.Fatalf("locator JSON keys %v and accepted fields %v disagree", values, locatorFields)
	}
	for _, name := range []string{"page_act", "capture_page"} {
		raw, err := config.ReadEmbedded(config.ToolSchemasDir.Join(name + ".yaml"))
		testutil.FailErr(t, "read tool", err)
		entry, err := toolschema.ParseEntry(name, raw)
		testutil.FailErr(t, "parse tool", err)
		n := entry.Schema
		for _, key := range []string{"properties", "actions", "items", "properties"} {
			n, _ = n[key].(map[string]any)
		}
		to, _ := n["to"].(map[string]any)
		props, _ := to["properties"].(map[string]any)
		if len(props) != len(values) {
			t.Fatalf("%s drop locator fields %v", name, slices.Sorted(maps.Keys(props)))
		}
		for key := range values {
			for _, object := range []map[string]any{n, props} {
				property, _ := object[key].(map[string]any)
				if property["type"] != "string" {
					t.Fatalf("%s does not offer locator %q", name, key)
				}
			}
		}
	}
	b, err := json.Marshal(values)
	testutil.FailErr(t, "encode locator", err)
	var loc ActionLocator
	testutil.FailErr(t, "decode locator", json.Unmarshal(b, &loc))
	if !maps.Equal(loc.driverArgs(), values) {
		t.Fatalf("driver target %v, want %v", loc.driverArgs(), values)
	}
	assertTarget := func(args map[string]any, key string) {
		t.Helper()
		action := maps.Clone(args)
		action["type"] = ActionClick
		title := toolpresentation.Title("page_act", map[string]any{"actions": []any{action}})
		if !strings.Contains(title, values[key].(string)) {
			t.Errorf("target %s not presented in %q", key, title)
		}
	}
	for key, value := range values {
		assertTarget(map[string]any{key: value}, key)
	}
	assertTarget(values, "label")
}

func TestWaitForDrivesEveryAcceptedField(t *testing.T) {
	t.Parallel()
	action := CaptureAction{Type: browserStepWaitFor, ActionLocator: ActionLocator{Selector: "#done", Text: "settled"}, Gone: true}
	args := action.waitForArgs()
	fields := stepKinds[action.Type].fields
	if !slices.Equal(slices.Sorted(maps.Keys(args)), slices.Sorted(slices.Values(fields))) || args["gone"] != action.Gone || args["text"] != action.Text || args["selector"] != action.Selector {
		t.Fatalf("wait_for fields %v projected as %v", fields, args)
	}
}
