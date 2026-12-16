package browser

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
)

// locatorFields name an element; every targeted step reads them.
var locatorFields = []string{"testid", "selector", "role", "label", "text"}

// stepTimeout is the deadline class the host gives a step's driver call.
type stepTimeout int

const (
	// stepTimeoutNone is for a step that waits on no target.
	stepTimeoutNone stepTimeout = iota
	stepTimeoutTarget
	stepTimeoutWaitFor
)

// stepKind declares one drive step type.
type stepKind struct {
	// fields are the fields beyond wait that the step reads; wait applies to
	// every step.
	fields []string
	// sendsInput steps report what the page did in response.
	sendsInput bool
	timeout    stepTimeout
}

func targeted(extra ...string) []string {
	return append(append([]string(nil), locatorFields...), extra...)
}

var stepKinds = map[string]stepKind{
	browserStepClick:   {fields: targeted("button", "count", "modifiers"), sendsInput: true, timeout: stepTimeoutTarget},
	browserStepHover:   {fields: targeted("hold_ms"), sendsInput: true, timeout: stepTimeoutTarget},
	browserStepDrag:    {fields: targeted("to", "by", "hold_ms"), sendsInput: true, timeout: stepTimeoutTarget},
	browserStepScroll:  {fields: targeted("by"), sendsInput: true, timeout: stepTimeoutTarget},
	browserStepFill:    {fields: targeted("value"), sendsInput: true, timeout: stepTimeoutTarget},
	browserStepType:    {fields: targeted("value"), sendsInput: true, timeout: stepTimeoutTarget},
	browserStepSelect:  {fields: targeted("value"), sendsInput: true, timeout: stepTimeoutTarget},
	browserStepPress:   {fields: []string{"key"}, sendsInput: true},
	browserStepRoute:   {fields: []string{"routes"}},
	browserStepWaitFor: {fields: []string{"selector", "text", "gone"}, timeout: stepTimeoutWaitFor},
	browserStepWait:    {},
}

// stepTimeoutMS is the deadline the host gives a step's driver call; zero
// for a step that waits on no target.
func stepTimeoutMS(kind string) int {
	switch stepKinds[kind].timeout {
	case stepTimeoutWaitFor:
		return waitForTimeoutMS
	case stepTimeoutTarget:
		return targetTimeoutMS
	case stepTimeoutNone:
		return 0
	}
	return 0
}

// setFields lists the step-specific fields a step carries, in schema order.
func (a CaptureAction) setFields() []string {
	var out []string
	add := func(name string, set bool) {
		if set {
			out = append(out, name)
		}
	}
	add("testid", a.Testid != "")
	add("selector", a.Selector != "")
	add("role", a.Role != "")
	add("label", a.Label != "")
	add("text", a.Text != "")
	add("value", a.Value != "")
	add("key", a.Key != "")
	add("modifiers", len(a.Modifiers) > 0)
	add("button", a.Button != "")
	add("count", a.Count != 0)
	add("to", a.To != nil)
	add("by", a.By != nil)
	add("hold_ms", a.HoldMS != 0)
	add("routes", len(a.Routes) > 0)
	add("gone", a.Gone)
	return out
}

// validateActions refuses, before any step runs, a batch over the step bound
// or one with a step carrying a field its type does not read.
func validateActions(actions []CaptureAction) error {
	if len(actions) > MaxCaptureActions {
		return browserengine.Reject(policycode.CaptureActionsBounds, map[string]any{"count": len(actions), "max": MaxCaptureActions})
	}
	for i, act := range actions {
		step, known := stepKinds[act.kind()]
		reads := step.fields
		if !known {
			continue
		}
		var unused []string
		for _, field := range act.setFields() {
			if !containsField(reads, field) {
				unused = append(unused, field)
			}
		}
		if len(unused) == 0 {
			continue
		}
		return browserengine.Reject(policycode.CaptureActionFieldsUnused, map[string]any{
			"index":         strconv.Itoa(i),
			"type":          act.kind(),
			"unused_fields": strings.Join(unused, ", "),
			"step_fields":   strings.Join(append(append([]string(nil), reads...), "wait"), ", "),
		})
	}
	return nil
}

func containsField(fields []string, name string) bool {
	for _, f := range fields {
		if f == name {
			return true
		}
	}
	return false
}
