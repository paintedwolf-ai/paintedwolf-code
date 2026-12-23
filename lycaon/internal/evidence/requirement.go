package evidence

// requirementGateTypes declares the gate types whose requirement another gate
// type's evidence answers: a test check is answered by verify evidence. A gate
// type not listed answers its own requirement.
var requirementGateTypes = map[GateType]GateType{
	GateTypeTest: GateTypeVerify,
}

// RequirementGateType returns the gate type whose evidence answers an
// evidence_passed:<gate> requirement.
func RequirementGateType(gate GateType) GateType {
	if answer, ok := requirementGateTypes[gate]; ok {
		return answer
	}
	return gate
}
