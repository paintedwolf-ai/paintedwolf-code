package oarcore

import "strings"

// CheckCondition type-checks source against env.
func CheckCondition(source string, env *Environment) error {
	if strings.TrimSpace(source) == "" {
		return nil
	}
	ast, err := parseCondition(source)
	if err != nil {
		return err
	}
	if env != nil && env.ExpressionNodesMax > 0 {
		if n := countNodes(ast); n > env.ExpressionNodesMax {
			return loadErr("[OAR-EXPR-19] condition has %d parse-tree nodes, above this engine's limit of %d", n, env.ExpressionNodesMax)
		}
	}
	typ, _, err := checkCondition(ast, env)
	if err != nil {
		return err
	}
	if typ != TypeBool {
		return loadErr("[OAR-FACT-3] when must have type bool")
	}
	return nil
}

// CompileCondition checks a standalone condition and returns it as a rule
// whose condition it is, so its atoms can be listed and evaluated.
func CompileCondition(source string, env *Environment) (*Rule, error) {
	if err := CheckCondition(source, env); err != nil {
		return nil, err
	}
	root, err := parseCondition(source)
	if err != nil {
		return nil, err
	}
	_, refs, err := checkCondition(root, env)
	if err != nil {
		return nil, err
	}
	return &Rule{When: root, Refs: refs, environment: env}, nil
}
