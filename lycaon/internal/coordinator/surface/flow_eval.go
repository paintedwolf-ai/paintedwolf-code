package surface

import (
	"fmt"
	"strconv"
	"strings"
)

// EvaluateFlow walks table rules FIRST-hit against facts and resolves the output surface.
func EvaluateFlow(table FlowTable, facts SurfaceFacts) (FlowEvaluation, error) {
	vars := facts.AsMap()
	for i, rule := range table.Rules {
		holds, err := ruleWhenHolds(rule.When, vars)
		if err != nil {
			return FlowEvaluation{}, fmt.Errorf("coordinator flow: rule %d: %w", i, err)
		}
		if !holds {
			continue
		}
		surfaceID, err := resolveFlowOutput(rule.Out, vars)
		if err != nil {
			return FlowEvaluation{}, fmt.Errorf("coordinator flow: rule %d: %w", i, err)
		}
		base, err := CoordinatorSurfaceModeRef(surfaceID)
		if err != nil {
			return FlowEvaluation{}, fmt.Errorf("coordinator flow: rule %d: %w", i, err)
		}
		return FlowEvaluation{
			SurfaceID:      surfaceID,
			BaseModeRef:    base,
			MatchedRuleIdx: i,
		}, nil
	}
	surfaceID, err := resolveFlowOutput(table.Default, vars)
	if err != nil {
		return FlowEvaluation{}, fmt.Errorf("coordinator flow: default: %w", err)
	}
	base, err := CoordinatorSurfaceModeRef(surfaceID)
	if err != nil {
		return FlowEvaluation{}, fmt.Errorf("coordinator flow: default: %w", err)
	}
	return FlowEvaluation{
		SurfaceID:      surfaceID,
		BaseModeRef:    base,
		MatchedRuleIdx: -1,
	}, nil
}

func ruleWhenHolds(conds []FlowCondition, vars map[string]any) (bool, error) {
	for _, cond := range conds {
		holds, err := flowConditionHolds(cond, vars)
		if err != nil {
			return false, err
		}
		if !holds {
			return false, nil
		}
	}
	return true, nil
}

func flowConditionHolds(cond FlowCondition, vars map[string]any) (bool, error) {
	switch cond.Comparator {
	case FlowCmpEq:
		return flowFactEq(vars, cond.Fact, cond.EqBool, cond.EqString), nil
	case FlowCmpGt0:
		n, ok := flowFactInt(vars, cond.Fact)
		return ok && n > 0, nil
	case FlowCmpPresent:
		return flowFactPresent(vars, cond.Fact)
	case FlowCmpAbsent:
		present, err := flowFactPresent(vars, cond.Fact)
		if err != nil {
			return false, err
		}
		return !present, nil
	default:
		return false, fmt.Errorf("surface: unsupported flow comparator %d", cond.Comparator)
	}
}

func flowFactEq(vars map[string]any, fact string, wantBool bool, wantString string) bool {
	v, ok := vars[fact]
	if !ok {
		return false
	}
	if wantString != "" {
		// An integer fact compares by value; the loader keeps integer cells as their decimal text.
		if n, isInt := v.(int); isInt {
			return strconv.Itoa(n) == wantString
		}
		return flowFactString(vars, fact) == wantString
	}
	b, ok := v.(bool)
	return ok && b == wantBool
}

func flowFactPresent(vars map[string]any, fact string) (bool, error) {
	v, ok := vars[fact]
	if !ok {
		return false, nil
	}
	switch t := v.(type) {
	case nil:
		return false, nil
	case string:
		return strings.TrimSpace(t) != "", nil
	case bool:
		return t, nil
	case int:
		return t != 0, nil
	case int64:
		return t != 0, nil
	case float64:
		return t != 0, nil
	case []string:
		return len(t) > 0, nil
	default:
		return false, fmt.Errorf("surface: unsupported flow fact type %T", v)
	}
}

func flowFactString(vars map[string]any, fact string) string {
	v, ok := vars[fact]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func flowFactInt(vars map[string]any, fact string) (int, bool) {
	v, ok := vars[fact]
	if !ok {
		return 0, false
	}
	n, ok := v.(int)
	return n, ok
}

func resolveFlowOutput(out FlowOutput, vars map[string]any) (string, error) {
	if uf := strings.TrimSpace(out.UseFact); uf != "" {
		id := flowFactString(vars, uf)
		if id == "" {
			return "", fmt.Errorf("use_fact %q is empty", uf)
		}
		return id, nil
	}
	if id := strings.TrimSpace(out.SurfaceID); id != "" {
		return id, nil
	}
	dispatchOn := strings.TrimSpace(out.DispatchOn)
	if dispatchOn == "" {
		return "", fmt.Errorf("output has no surface")
	}
	key := flowFactString(vars, dispatchOn)
	if key == "" {
		key = "_"
	}
	if id, ok := out.Cases[key]; ok {
		return strings.TrimSpace(id), nil
	}
	def := strings.TrimSpace(out.Default)
	if def == "" {
		return "", fmt.Errorf("dispatch_on %q: no case for %q and no default", dispatchOn, key)
	}
	return def, nil
}
