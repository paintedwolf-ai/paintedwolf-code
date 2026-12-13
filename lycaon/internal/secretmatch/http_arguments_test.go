package secretmatch_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// httpRequestSchema returns the schema and declarations of the tool whose
// secret_reference_surface is http_request.
func httpRequestSchema(t *testing.T) toolschema.Entry {
	t.Helper()
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load native tool manifest: %v", err)
	}
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("load bundled schemas: %v", err)
	}
	for _, row := range cfg.ToolContractRows() {
		if row.SecretReferenceSurface == nativemanifest.SecretSurfaceHTTPRequest {
			return schemas.Tools[row.Tool]
		}
	}
	t.Fatal("no tool has the http_request secret reference surface")
	return toolschema.Entry{}
}

// schemaArgument is one property reached by walking the schema.
type schemaArgument struct {
	segments []string // EgressPath segments
	siblings map[string]any
}

// walkSchemaArguments visits properties, entering one's children while visit
// returns true.
func walkSchemaArguments(props map[string]any, segments []string, visit func(schemaArgument) bool) {
	for name, raw := range props {
		schema, _ := raw.(map[string]any)
		path := append(slices.Clone(segments), name)
		if !visit(schemaArgument{segments: path, siblings: props}) {
			continue
		}
		if nested, ok := schema["properties"].(map[string]any); ok {
			walkSchemaArguments(nested, path, visit)
		}
		items, _ := schema["items"].(map[string]any)
		if nested, ok := items["properties"].(map[string]any); ok {
			walkSchemaArguments(nested, append(path, toolschema.EgressItems), visit)
		}
	}
}

// instance builds arguments holding value at segments (element 0 for
// arrays), with extra merged into the innermost object, and its JSON pointer.
func instance(segments []string, value any, extra map[string]any) (map[string]any, string) {
	var pointer strings.Builder
	var build func(i int) any
	build = func(i int) any {
		if i == len(segments) {
			return value
		}
		if segments[i] == toolschema.EgressItems {
			pointer.WriteString("/0")
			return []any{build(i + 1)}
		}
		pointer.WriteString("/" + segments[i])
		object := map[string]any{}
		if i == len(segments)-1 {
			for key, v := range extra {
				object[key] = v
			}
		}
		object[segments[i]] = build(i + 1)
		return object
	}
	args := build(0).(map[string]any)
	return args, pointer.String()
}

type screening struct{ consumed, head, body bool }

func screened(args map[string]any, pointer string) screening {
	return screening{
		consumed: secretmatch.HTTPArgumentConsumed(args, pointer),
		head:     secretmatch.HTTPHeaderArgumentConsumed(args, pointer),
		body:     secretmatch.HTTPBodyArgumentConsumed(args, pointer),
	}
}

func declaredScreening(decl toolschema.ArgumentEgress, sent bool) screening {
	if !decl.Egress || !sent {
		return screening{}
	}
	return screening{consumed: true, head: decl.Part == toolschema.EgressPartHead, body: decl.Part == toolschema.EgressPartBody}
}

// siblingState is one state of a condition's sibling and whether it satisfies
// the condition.
type siblingState struct {
	extra map[string]any
	sent  bool
}

// siblingStates lists the condition sibling's possible states.
func siblingStates(when *toolschema.EgressCondition, sibling map[string]any) []siblingState {
	if when.Empty {
		return []siblingState{
			{extra: nil, sent: true},
			{extra: map[string]any{when.Sibling: ""}, sent: true},
			{extra: map[string]any{when.Sibling: "present"}, sent: false},
		}
	}
	states := []siblingState{{extra: nil, sent: false}}
	values := []any{"present"}
	if enum, ok := sibling["enum"].([]any); ok {
		values = slices.Clone(enum)
	}
	if when.Equals != "" {
		values = append(values, " "+strings.ToUpper(when.Equals)+" ")
	}
	for _, v := range values {
		text, _ := v.(string)
		sent := when.Equals == "" || strings.EqualFold(strings.TrimSpace(text), when.Equals)
		states = append(states, siblingState{extra: map[string]any{when.Sibling: v}, sent: sent})
	}
	return states
}

func TestHTTPArgumentScreeningFollowsSchemaDeclarations(t *testing.T) {
	entry := httpRequestSchema(t)
	props, _ := entry.Schema["properties"].(map[string]any)
	var declared int
	walkSchemaArguments(props, nil, func(arg schemaArgument) bool {
		key := toolschema.EgressPath(arg.segments...)
		decl, ok := entry.Egress[key]
		if !ok {
			// A structured argument is a container; a string in its place is off-schema.
			args, pointer := instance(arg.segments, "value", nil)
			if got := screened(args, pointer); got != (screening{consumed: true, head: true, body: true}) {
				t.Errorf("%s: undeclared container screening = %+v, want screened as head and body", pointer, got)
			}
			return true
		}
		declared++
		states := []siblingState{{sent: true}}
		if decl.When != nil {
			sibling, _ := arg.siblings[decl.When.Sibling].(map[string]any)
			states = siblingStates(decl.When, sibling)
		}
		for _, state := range states {
			want := declaredScreening(decl, state.sent)
			for _, value := range []any{"value", map[string]any{"nested": "value"}} {
				args, pointer := instance(arg.segments, value, state.extra)
				if _, nested := value.(map[string]any); nested {
					pointer += "/nested"
				}
				if got := screened(args, pointer); got != want {
					t.Errorf("%s with %v: screening = %+v, want %+v", pointer, state.extra, got, want)
				}
			}
		}
		return false
	})
	if declared != len(entry.Egress) {
		t.Fatalf("walked %d declarations of %d", declared, len(entry.Egress))
	}
}

func TestHTTPArgumentScreeningCoversArgumentsTheSchemaLacks(t *testing.T) {
	entry := httpRequestSchema(t)
	props, _ := entry.Schema["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	unknown := strings.Join(names, "_")
	want := screening{consumed: true, head: true, body: true}
	walkSchemaArguments(props, nil, func(arg schemaArgument) bool {
		if _, declared := entry.Egress[toolschema.EgressPath(arg.segments...)]; declared {
			return false
		}
		for _, segments := range [][]string{
			append(slices.Clone(arg.segments), unknown),
			append(slices.Clone(arg.segments), "not-an-index", unknown),
		} {
			args, pointer := instance(segments, "value", nil)
			if got := screened(args, pointer); got != want {
				t.Errorf("%s: screening = %+v, want %+v", pointer, got, want)
			}
		}
		return true
	})
	args, pointer := instance([]string{unknown}, "value", nil)
	if got := screened(args, pointer); got != want {
		t.Errorf("%s: screening = %+v, want %+v", pointer, got, want)
	}
}
