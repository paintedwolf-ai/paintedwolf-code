package runrows

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// read takes the columns of r. A column left out or NULL is a value left out.
func (p *prepared) read(r recordrelations.WriteRequest) error {
	c := columns{row: r.Values}
	switch r.Operation {
	case PlanLeg:
		leg := runstate.FanoutPlanLeg{AgentType: c.text("agent_type"), Subject: c.text("subject"), Prompt: c.text("prompt")}
		c.json("done_when", &leg.DoneWhen)
		if r.Values["scope"] != nil {
			leg.Scope = &api.TaskScope{}
			c.json("scope", leg.Scope)
		}
		p.Leg, p.Plan = &leg, planText{Rationale: strings.TrimSpace(c.text("rationale")), ThreatModel: strings.TrimSpace(c.text("threat_model"))}
	case LeavePhase:
		p.Transition = strings.TrimSpace(c.text("transition_id"))
	case GiveVerdict:
		p.Verdict = map[string]any{}
		for _, column := range []string{"verdict", "cited_evidence", "cited_urls"} {
			if r.Values[column] == nil {
				continue
			}
			var value any
			c.json(column, &value)
			p.Verdict[column] = value
		}
	default:
		return unknownOperation(r)
	}
	return c.err
}

// columns reads values and keeps the first refusal.
type columns struct {
	row map[string]any
	err error
}

func (c *columns) refuse(column, reason string) {
	if c.err == nil {
		c.err = &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"field": column, "reason": reason}}
	}
}

// text never takes a number or a blob for text, since an approval would show
// another value than the one that is stored.
func (c *columns) text(column string) string {
	value := c.row[column]
	if value == nil {
		return ""
	}
	text, ok := value.(string)
	if !ok || !utf8.ValidString(text) {
		c.refuse(column, "expected_text")
		return ""
	}
	return text
}

func (c *columns) json(column string, into any) {
	text := c.text(column)
	if text == "" && c.row[column] == nil || c.err != nil {
		return
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if dec.Decode(into) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		c.refuse(column, "expected_json")
	}
}

// legArgs is a leg as its approval shows it.
func legArgs(leg runstate.FanoutPlanLeg) map[string]any {
	out := map[string]any{"agent_type": leg.AgentType, "subject": leg.Subject, "prompt": leg.Prompt}
	if len(leg.DoneWhen) > 0 {
		out["done_when"] = leg.DoneWhen
	}
	if leg.Scope != nil {
		out["scope"] = leg.Scope
	}
	return out
}

func decode(r recordrelations.WriteRequest) (prepared, error) {
	var out prepared
	if len(r.Prepared) == 0 {
		return out, fmt.Errorf("%w: workflow row %d", recordcommits.ErrPreparedUnreadable, r.Position)
	}
	dec := json.NewDecoder(bytes.NewReader(r.Prepared))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: workflow row %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return out, nil
}
