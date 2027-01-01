package runrows

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workflow/rowcolumns"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// read takes the columns of r. A column left out or NULL is a value left out.
func (p *prepared) read(r recordrelations.WriteRequest) error {
	c := rowcolumns.Reader{Row: r.Values}
	switch r.Operation {
	case PlanLeg:
		leg := runstate.FanoutPlanLeg{AgentType: c.Text("agent_type"), Subject: c.Text("subject"), Prompt: c.Text("prompt")}
		c.JSON("done_when", &leg.DoneWhen)
		if r.Values["scope"] != nil {
			leg.Scope = &api.TaskScope{}
			c.JSON("scope", leg.Scope)
		}
		p.Leg, p.Plan = &leg, planText{Rationale: strings.TrimSpace(c.Text("rationale")), ThreatModel: strings.TrimSpace(c.Text("threat_model"))}
	case LeavePhase:
		p.Transition = strings.TrimSpace(c.Text("transition_id"))
	case GiveVerdict, RepairVerdict:
		p.Verdict = map[string]any{}
		for _, column := range []string{"verdict", "cited_evidence", "cited_urls"} {
			if r.Values[column] == nil {
				continue
			}
			// Text that is no JSON stays as it is: the refusal of the verdict
			// says where it breaks.
			text := c.Text(column)
			var value any = text
			if json.Valid([]byte(text)) {
				c.JSON(column, &value)
			}
			p.Verdict[column] = value
		}
	default:
		return unknownOperation(r)
	}
	return c.Err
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
