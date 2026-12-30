package vocabsets

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"
)

// Only direct payloads count. An assigned dictionary can also be used for
// membership, and a nested dictionary may have a different contract.
func (s pySource) requestDestination(body *gotreesitter.Node, members int) string {
	args := body.Parent()
	if s.kind(args) != "argument_list" || body.NamedChildCount() != members {
		return ""
	}
	callee := s.text(s.field(args.Parent(), "function"))
	at := func(i int) string { return s.literal(args.NamedChild(i)) }
	switch callee {
	case "accepted":
		if args.NamedChildCount() == 5 && at(1) == "POST" && args.NamedChild(3).StartByte() == body.StartByte() {
			return at(2)
		}
	case "client.req":
		if args.NamedChildCount() == 3 && at(0) == "POST" && args.NamedChild(2).StartByte() == body.StartByte() {
			return at(1)
		}
	case "smoke_workers.invoke":
		if args.NamedChildCount() == 4 && at(2) == "edit" && args.NamedChild(3).StartByte() == body.StartByte() {
			return "edit"
		}
	}
	return ""
}

type requestObject struct {
	Type       string
	Properties map[string]any
	Required   []string
	Dependent  map[string][]string `yaml:"dependentRequired"`
	Additional *bool               `yaml:"additionalProperties"`
}

// Compare the separately packaged clients with the host document. A
// transport's required fields are a lower bound, not its whole vocabulary.
func verifyRequestFields(r *invariants.Run, sets []LiteralSet) {
	var api struct {
		Paths map[string]struct {
			Post struct {
				Body struct {
					Content map[string]struct {
						Schema struct {
							Ref string `yaml:"$ref"`
						}
					}
				} `yaml:"requestBody"`
			}
		}
		Components struct{ Schemas map[string]yaml.Node }
	}
	r.Must(invariants.OpenAPI(r.Corpus).Decode(&api))
	var edit struct{ Schema requestObject }
	r.Must(yaml.Unmarshal(r.Bytes(platformTools+"operation-schemas/edit.yaml"), &edit))
	const installed = "scripts/linux_release/installed_cases/workflow.py"
	const portable = "scripts/portable-python-qual/native-qual/qual_runtime.py"
	clients := []struct{ file, binding, route string }{
		{installed, "ToolTurn/__enter__/accepted()/dictionary", "/v1/providers"},
		{installed, "ToolTurn/__enter__/=session/accepted()/dictionary", "/v1/sessions"},
		{portable, "open_build_session/client.req()/dictionary", "/v1/providers"},
		{portable, "open_build_session/=_, sess/client.req()/dictionary", "/v1/sessions"},
		{"scripts/coordinator-benchmark/smoke_grading.py", "verify_closeout/smoke_workers.invoke()/dictionary", "edit"},
	}
	for _, client := range clients {
		var schema requestObject
		route := snib.InputSite{File: platformTools + "operation-schemas/edit.yaml", Key: client.route}
		if client.route != "edit" {
			route.File = "docs/openapi.yaml"
		}
		if client.route == "edit" {
			schema = edit.Schema
		} else {
			ref := api.Paths[client.route].Post.Body.Content["application/json"].Schema.Ref
			name, valid := strings.CutPrefix(ref, "#/components/schemas/")
			node, ok := api.Components.Schemas[name]
			if !valid || !ok {
				r.ReportInput(route, invariants.ID{Call: "check", Finding: "violation", Key: route.Key}, "%s: missing request schema %q", client.route, ref)
				continue
			}
			r.Must(node.Decode(&schema))
		}
		if schema.Type != "object" || schema.Additional == nil || *schema.Additional || len(schema.Required) == 0 {
			r.ReportInput(route, invariants.ID{Call: "check", Finding: "violation", Key: route.Key}, "%s: expected a closed request schema with required properties", client.route)
			continue
		}
		count := 0
		for i, s := range sets {
			if s.File != client.file || s.Location != client.binding || s.Request != client.route {
				continue
			}
			count++
			required := slices.Clone(schema.Required)
			for _, key := range s.Members {
				if _, ok := schema.Properties[key]; !ok {
					r.ReportInput(s.site(s.File+":"+key), invariants.ID{Call: "check", Finding: "violation", Key: s.site(s.File + ":" + key).Key}, "unknown %s field %s", client.route, key)
				}
				required = append(required, schema.Dependent[key]...)
			}
			for _, key := range required {
				if !slices.Contains(s.Members, key) {
					r.ReportInput(s.site(s.File+":"+key), invariants.ID{Call: "check", Finding: "violation", Key: s.site(s.File + ":" + key).Key}, "missing %s field %s", client.route, key)
				}
			}
			sets[i].NonSet = "checked direct request body"
		}
		if count != 1 {
			r.ReportInput(snib.InputSite{File: client.file, Key: client.binding}, invariants.ID{Call: "check", Finding: "violation", Key: client.binding}, "%s %s: expected one direct %s request, got %d", client.file, client.binding, client.route, count)
		}
	}
}
