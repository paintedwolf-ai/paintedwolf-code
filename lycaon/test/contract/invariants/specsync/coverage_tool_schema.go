package specsync

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/verdictcall"
)

const (
	maxCoverageSchemaDepth = 8
	wireSchemaRefPrefix    = "#/components/schemas/"
	// verdictColumn stands for the shape of a verdict, which no tool carries.
	verdictColumn = "verdicts.verdict"
)

// compareCoverageToolSchemas verifies that a tool's coverage_review schema
// agrees with OpenAPI CoverageReview, CoverageAssessment, and common input
// fields of CitationGroundingCitedEvidence without admitting values the typed
// Go decoders reject.
func compareCoverageToolSchemas(toolName string, rawArgsSchema map[string]any, wireSchemas map[string]any) []string {
	review, errs := extractCoverageReviewSchema(toolName, rawArgsSchema)
	if len(errs) > 0 {
		return errs
	}
	wireReview := asMap(wireSchemas["CoverageReview"])
	if wireReview == nil {
		return []string{fmt.Sprintf("%s.coverage_review: OpenAPI CoverageReview schema is missing", toolName)}
	}
	violations := compareSchemaNode(
		toolName+".coverage_review",
		review,
		wireReview,
		wireSchemas,
		true,
		0,
	)
	// Preserve explicit named CoverageDisposition parity even if wire
	// CoverageAssessment flattens disposition to a bare string.
	dispPath := toolName + ".coverage_review.assessments[].disposition"
	dispSchema := asMap(wireSchemas["CoverageDisposition"])
	if dispSchema == nil {
		violations = append(violations, fmt.Sprintf("%s: OpenAPI CoverageDisposition schema is missing", dispPath))
	} else {
		wireDisp, wErr := strictStringList(dispPath, "CoverageDisposition enum", dispSchema["enum"])
		assessment := schemaChild(schemaChild(review, "assessments"), "items")
		toolDisp, tErr := strictStringList(dispPath, "tool enum", schemaChild(assessment, "disposition")["enum"])
		if wErr != nil {
			violations = append(violations, wErr.Error())
		}
		if tErr != nil {
			violations = append(violations, tErr.Error())
		}
		if wErr == nil && tErr == nil && !slices.Equal(wireDisp, toolDisp) {
			violations = append(violations, fmt.Sprintf("%s: tool enum %v does not match CoverageDisposition %v", dispPath, toolDisp, wireDisp))
		}
	}
	return violations
}

func extractCoverageReviewSchema(toolName string, rawArgsSchema map[string]any) (map[string]any, []string) {
	if toolName == verdictColumn {
		catalog, err := verdictcall.Shipped()
		if err != nil {
			return nil, []string{fmt.Sprintf("%s: load verdict members: %v", toolName, err)}
		}
		verdict, err := catalog.Compose(workflowdef.ReviewLoopDef{
			VerdictSchema: map[string]string{
				"verdict":  "ACCEPTED|REVISE",
				"coverage": workflowdef.VerdictCoverageType,
			},
		}, nil)
		if err != nil {
			return nil, []string{fmt.Sprintf("%s: compose verdict schema: %v", toolName, err)}
		}
		review := schemaChild(verdict, "coverage")
		if review == nil {
			return nil, []string{fmt.Sprintf("%s: composed verdict schema missing coverage_review member", toolName)}
		}
		return review, nil
	}
	review := schemaChild(rawArgsSchema, "coverage_review")
	if review == nil {
		return nil, []string{fmt.Sprintf("%s: schema missing coverage_review property", toolName)}
	}
	return review, nil
}

func compareSchemaNode(
	path string,
	toolNode map[string]any,
	wireNode map[string]any,
	wireSchemas map[string]any,
	exactObject bool,
	depth int,
) []string {
	if depth > maxCoverageSchemaDepth {
		return []string{fmt.Sprintf("%s: schema recursion depth exceeded limit %d", path, maxCoverageSchemaDepth)}
	}
	if toolNode == nil || wireNode == nil {
		return []string{fmt.Sprintf("%s: tool or wire schema node is missing", path)}
	}
	if _, hasRef := toolNode["$ref"]; hasRef {
		return []string{fmt.Sprintf("%s: tool schema contains unresolved $ref", path)}
	}
	resolvedWire, err := resolveWireSchema(path, wireNode, wireSchemas, map[string]bool{}, 0)
	if err != nil {
		return []string{err.Error()}
	}

	var violations []string
	for _, unsupported := range []string{"oneOf", "allOf", "not"} {
		if _, ok := toolNode[unsupported]; ok {
			violations = append(violations, fmt.Sprintf("%s: unsupported tool schema combinator %q", path, unsupported))
		}
		if _, ok := resolvedWire[unsupported]; ok {
			violations = append(violations, fmt.Sprintf("%s: unsupported wire schema combinator %q", path, unsupported))
		}
	}
	if len(violations) > 0 {
		return violations
	}

	toolType, err := schemaTypeString(path, "tool", toolNode)
	if err != nil {
		return []string{err.Error()}
	}
	wireType, err := schemaTypeString(path, "wire", resolvedWire)
	if err != nil {
		return []string{err.Error()}
	}
	if toolType != wireType {
		return []string{fmt.Sprintf("%s: tool type %q does not match wire type %q", path, toolType, wireType)}
	}

	if _, hasWireEnum := resolvedWire["enum"]; hasWireEnum {
		wireEnum, wErr := strictStringList(path, "wire enum", resolvedWire["enum"])
		toolEnum, tErr := strictStringList(path, "tool enum", toolNode["enum"])
		if wErr != nil {
			violations = append(violations, wErr.Error())
		}
		if tErr != nil {
			violations = append(violations, tErr.Error())
		}
		if wErr == nil && tErr == nil && !slices.Equal(wireEnum, toolEnum) {
			violations = append(violations, fmt.Sprintf("%s: tool enum %v does not match wire enum %v", path, toolEnum, wireEnum))
		}
	} else if _, hasToolEnum := toolNode["enum"]; hasToolEnum {
		if _, tErr := strictStringList(path, "tool enum", toolNode["enum"]); tErr != nil {
			violations = append(violations, tErr.Error())
		}
	}

	switch toolType {
	case "string", "integer", "number", "boolean":
		if _, hasAnyOf := toolNode["anyOf"]; hasAnyOf {
			violations = append(violations, fmt.Sprintf("%s: anyOf is not supported on %s", path, toolType))
		}
		return violations
	case "array":
		if _, hasAnyOf := toolNode["anyOf"]; hasAnyOf {
			violations = append(violations, fmt.Sprintf("%s: anyOf is not supported on array", path))
		}
		toolItems := asMap(toolNode["items"])
		wireItems := asMap(resolvedWire["items"])
		if toolItems == nil || wireItems == nil {
			violations = append(violations, fmt.Sprintf("%s[]: array schema missing items", path))
			return violations
		}
		// Top-level assessments[] must match CoverageAssessment exactly;
		// cited_evidence[] intentionally accepts input fields without host-enriched outputs.
		childExact := exactObject && !strings.HasSuffix(path, ".cited_evidence")
		violations = append(violations, compareSchemaNode(path+"[]", toolItems, wireItems, wireSchemas, childExact, depth+1)...)
		return violations
	case "object":
		return append(violations, compareObjectNode(path, toolNode, resolvedWire, wireSchemas, exactObject, depth)...)
	default:
		return append(violations, fmt.Sprintf("%s: unsupported schema type %q", path, toolType))
	}
}

func compareObjectNode(
	path string,
	toolNode map[string]any,
	wireNode map[string]any,
	wireSchemas map[string]any,
	exactObject bool,
	depth int,
) []string {
	var violations []string
	toolProps := asMap(toolNode["properties"])
	wireProps := asMap(wireNode["properties"])
	if toolProps == nil || wireProps == nil {
		return []string{fmt.Sprintf("%s: object schema missing properties", path)}
	}
	if toolNode["additionalProperties"] != false {
		violations = append(violations, fmt.Sprintf("%s: must set additionalProperties: false like the wire decoder", path))
	}

	toolNames := sortedNames(toolProps)
	wireNames := sortedNames(wireProps)
	if exactObject {
		if !slices.Equal(wireNames, toolNames) {
			violations = append(violations, fmt.Sprintf("%s: members %v do not match wire %v", path, toolNames, wireNames))
		}
		wireReq, wErr := strictStringList(path, "wire required", wireNode["required"])
		toolReq, tErr := strictStringList(path, "tool required", toolNode["required"])
		if wErr != nil {
			violations = append(violations, wErr.Error())
		}
		if tErr != nil {
			violations = append(violations, tErr.Error())
		}
		if wErr == nil && tErr == nil && !slices.Equal(wireReq, toolReq) {
			violations = append(violations, fmt.Sprintf("%s: required %v does not match wire %v", path, toolReq, wireReq))
		}
	} else {
		for _, name := range toolNames {
			if _, ok := wireProps[name]; !ok {
				violations = append(violations, fmt.Sprintf("%s.%s: undeclared in wire schema", path, name))
			}
		}
		if _, hasReq := toolNode["required"]; hasReq {
			toolReq, tErr := strictStringList(path, "tool required", toolNode["required"])
			if tErr != nil {
				violations = append(violations, tErr.Error())
			} else {
				for _, req := range toolReq {
					if _, ok := toolProps[req]; !ok {
						violations = append(violations, fmt.Sprintf("%s: required field %q is not declared in properties", path, req))
					}
				}
			}
		}
	}

	if rawAnyOf, hasAnyOf := toolNode["anyOf"]; hasAnyOf {
		violations = append(violations, validateNarrowingAnyOf(path, rawAnyOf, toolProps)...)
	}

	for _, name := range toolNames {
		rawWireProp, exists := wireProps[name]
		if !exists {
			continue
		}
		wireProp := asMap(rawWireProp)
		if wireProp == nil {
			violations = append(violations, fmt.Sprintf("%s.%s: malformed wire property schema (got %T)", path, name, rawWireProp))
			continue
		}
		toolProp := asMap(toolProps[name])
		violations = append(violations, compareSchemaNode(path+"."+name, toolProp, wireProp, wireSchemas, exactObject, depth+1)...)
	}
	return violations
}

// validateNarrowingAnyOf allows an object-level anyOf only when every branch
// solely requires declared properties (e.g. requiring handle or path). Any
// branch adding types, properties, or other keywords is rejected.
func validateNarrowingAnyOf(path string, raw any, declaredProps map[string]any) []string {
	branches, ok := raw.([]any)
	if !ok || len(branches) == 0 {
		return []string{fmt.Sprintf("%s: anyOf must be a non-empty array", path)}
	}
	var violations []string
	for i, rawBranch := range branches {
		branchPath := fmt.Sprintf("%s.anyOf[%d]", path, i)
		branch, ok := rawBranch.(map[string]any)
		if !ok || len(branch) == 0 {
			violations = append(violations, fmt.Sprintf("%s: branch must be a non-empty object", branchPath))
			continue
		}
		for key := range branch {
			if key != "required" {
				violations = append(violations, fmt.Sprintf("%s: unsupported disjunction keyword %q cannot be assumed to narrow", branchPath, key))
			}
		}
		reqRaw, hasReq := branch["required"]
		if !hasReq {
			violations = append(violations, fmt.Sprintf("%s: narrowing branch must declare required", branchPath))
			continue
		}
		reqs, err := strictStringList(branchPath, "required", reqRaw)
		if err != nil {
			violations = append(violations, err.Error())
			continue
		}
		if len(reqs) == 0 {
			violations = append(violations, fmt.Sprintf("%s: required must be non-empty", branchPath))
			continue
		}
		for _, field := range reqs {
			if _, ok := declaredProps[field]; !ok {
				violations = append(violations, fmt.Sprintf("%s: required field %q is not declared in parent properties", branchPath, field))
			}
		}
	}
	return violations
}

func resolveWireSchema(
	path string,
	node map[string]any,
	wireSchemas map[string]any,
	seen map[string]bool,
	depth int,
) (map[string]any, error) {
	if depth > maxCoverageSchemaDepth {
		return nil, fmt.Errorf("%s: wire $ref depth exceeded limit %d", path, maxCoverageSchemaDepth)
	}
	rawRef, hasRef := node["$ref"]
	if !hasRef {
		return node, nil
	}
	ref, ok := rawRef.(string)
	if !ok || !strings.HasPrefix(ref, wireSchemaRefPrefix) {
		return nil, fmt.Errorf("%s: unsupported or malformed wire $ref %v", path, rawRef)
	}
	if seen[ref] {
		return nil, fmt.Errorf("%s: cyclic wire $ref %q", path, ref)
	}
	name := strings.TrimPrefix(ref, wireSchemaRefPrefix)
	target := asMap(wireSchemas[name])
	if target == nil {
		return nil, fmt.Errorf("%s: unresolved wire $ref %q", path, ref)
	}
	nextSeen := make(map[string]bool, len(seen)+1)
	for k, v := range seen {
		nextSeen[k] = v
	}
	nextSeen[ref] = true
	return resolveWireSchema(path, target, wireSchemas, nextSeen, depth+1)
}

func schemaTypeString(path, side string, node map[string]any) (string, error) {
	raw, ok := node["type"]
	if !ok {
		return "", fmt.Errorf("%s: %s schema is missing type", path, side)
	}
	typ, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s: %s schema type must be a single string, got %T", path, side, raw)
	}
	switch typ {
	case "string", "integer", "number", "boolean", "array", "object":
		return typ, nil
	default:
		return "", fmt.Errorf("%s: unsupported %s schema type %q", path, side, typ)
	}
}

func strictStringList(path, label string, raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: %s must be an array, got %T", path, label, raw)
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for i, item := range items {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%s: %s[%d] must be a string, got %T", path, label, i, item)
		}
		if seen[s] {
			return nil, fmt.Errorf("%s: %s contains duplicate entry %q", path, label, s)
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}
