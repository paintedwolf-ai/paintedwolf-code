// Package verdictcall composes the verdict that a review phase accepts from the
// catalog's verdict members.
package verdictcall

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// Members for the decision and for any type word the catalog does not name,
// which verdict_schema treats as free text.
const (
	memberDecision = "decision"
	memberText     = "text"
)

// Catalog holds the schemas of the verdict members, one per type word of
// verdict_schema, and that of a list of citations.
type Catalog struct {
	Citations map[string]any `yaml:"citations"`
	Members   map[string]any `yaml:"members"`
}

var shipped = sync.OnceValues(func() (Catalog, error) {
	data, err := config.Read(config.VerdictMembers)
	if err != nil {
		return Catalog{}, fmt.Errorf("read verdict members: %w", err)
	}
	var c Catalog
	if err := config.DecodeYAML(data, &c); err != nil {
		return Catalog{}, fmt.Errorf("parse verdict members: %w", err)
	}
	return c, c.validate()
})

// Shipped is the catalog of the platform pack. Its maps are shared, and Compose
// copies what it takes.
func Shipped() (Catalog, error) { return shipped() }

// validate refuses a catalog that cannot compose every type word.
func (c Catalog) validate() error {
	if len(c.Citations) == 0 {
		return fmt.Errorf("verdict members declare no citations")
	}
	for _, name := range []string{memberDecision, memberText, workflowdef.VerdictClaimsType, workflowdef.VerdictSetAsidesType, workflowdef.VerdictCoverageType} {
		if _, ok := c.Members[name].(map[string]any); !ok {
			return fmt.Errorf("verdict members declare no %q", name)
		}
	}
	return nil
}

// Compose builds the schema of the verdict that a review phase accepts. The
// catalog carries the copy; the phase supplies the decision values, claim
// statuses, rating questions, and follow-up policy.
func (c Catalog) Compose(rl workflowdef.ReviewLoopDef, brief *workflowdef.Brief) (map[string]any, error) {
	fields := make([]string, 0, len(rl.VerdictSchema))
	for field := range rl.VerdictSchema {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	members := make(map[string]any, len(fields))
	required := make([]any, 0, len(fields))
	for _, field := range fields {
		name := memberName(field, strings.TrimSpace(rl.VerdictSchema[field]))
		schema, ok := c.Members[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("verdict members have no %q for verdict member %q", name, field)
		}
		member := jsonvalue.CloneMap(schema)
		switch name {
		case memberDecision:
			member["enum"] = anySlice(rl.Decisions())
		case workflowdef.VerdictClaimsType:
			fillClaimsSchema(member, rl, brief)
		}
		bindCitations(member, c.Citations)
		members[field] = member
		required = append(required, field)
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             required,
		"properties":           members,
	}, nil
}

// Outline names the members of a composed verdict on one line.
func Outline(verdict map[string]any) string { return argdiag.Outline(verdict) }

// Attach gives a phase-exit view the composed verdict of its phase.
func Attach(view *inject.PhaseExitView, verdict map[string]any) {
	view.VerdictOutline = Outline(verdict)
	view.VerdictMembers = describe(nil, verdict, 0)
}

// describe lists the members of schema and of the objects inside it, each after
// the one that holds it.
func describe(out []inject.VerdictMember, schema map[string]any, depth int) []inject.VerdictMember {
	props, _ := schema["properties"].(map[string]any)
	required, _ := schema["required"].([]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		m := inject.VerdictMember{Name: name, Depth: depth, Optional: !slices.Contains(required, any(name))}
		m.About, _ = prop["description"].(string)
		m.Limit, _ = prop["maxLength"].(int)
		inner := prop
		if prop["type"] == "array" {
			m.List = true
			inner, _ = prop["items"].(map[string]any)
		}
		values, _ := inner["enum"].([]any)
		for _, v := range values {
			m.Values = append(m.Values, fmt.Sprint(v))
		}
		out = describe(append(out, m), inner, depth+1)
	}
	return out
}

func memberName(field, kind string) string {
	switch {
	case field == workflowdef.VerdictDecisionKey:
		return memberDecision
	case kind == workflowdef.VerdictClaimsType, kind == workflowdef.VerdictSetAsidesType, kind == workflowdef.VerdictCoverageType:
		return kind
	default:
		return memberText
	}
}

func fillClaimsSchema(member map[string]any, rl workflowdef.ReviewLoopDef, brief *workflowdef.Brief) {
	item, _ := member["items"].(map[string]any)
	props, _ := item["properties"].(map[string]any)
	if props == nil {
		return
	}
	if words := rl.StatusWords(); len(words) > 0 {
		status, _ := props["status"].(map[string]any)
		if status != nil {
			status["enum"] = anySlice(words)
		}
		// One declared word is the only valid value, so the host supplies it.
		if len(words) > 1 {
			required, _ := item["required"].([]any)
			item["required"] = append(required, "status")
		}
	}
	if answers, ok := props["answers"].(map[string]any); ok {
		if brief == nil || len(brief.Dimensions) == 0 {
			delete(props, "answers")
		} else {
			fillAnswersSchema(answers, brief)
		}
	}
	if rl.FollowupAttempts == 0 {
		delete(props, "question")
	}
}

func fillAnswersSchema(answers map[string]any, brief *workflowdef.Brief) {
	dims := make(map[string]any, len(brief.Dimensions))
	required := make([]any, 0, len(brief.Dimensions))
	for _, d := range brief.Dimensions {
		values := make([]any, 0, len(d.Values)+1)
		for _, v := range d.Values {
			values = append(values, v.ID)
		}
		if d.AllowUnknown {
			values = append(values, workflowdef.BriefUnknown)
		}
		dim := map[string]any{"type": "string", "enum": values}
		if q := strings.TrimSpace(d.Question); q != "" {
			dim["description"] = q
		}
		dims[d.ID] = dim
		required = append(required, d.ID)
	}
	answers["properties"] = dims
	answers["required"] = required
}

func anySlice(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// bindCitations expands the citation contract wherever a member cites evidence.
func bindCitations(node, citations map[string]any) {
	for key, value := range node {
		child, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if key == "cited_evidence" {
			bound := jsonvalue.CloneMap(citations)
			bound["description"] = child["description"]
			node[key] = bound
		} else {
			bindCitations(child, citations)
		}
	}
}
