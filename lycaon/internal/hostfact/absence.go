package hostfact

// AbsenceSemantics specifies how an absent observation behaves internally and outwardly.
type AbsenceSemantics string

const (
	// AbsenceZeroDefault presents absence as the spec-defined typed zero.
	AbsenceZeroDefault AbsenceSemantics = "zero_default"
	// AbsenceExplicitZeroDistinct tracks internal presence so absent and explicit zero differ
	// while preserving the spec-defined outward zero representation.
	AbsenceExplicitZeroDistinct AbsenceSemantics = "explicit_zero_distinct"
	// AbsenceRequired rejects evaluation when the observation is omitted in an applicable context.
	AbsenceRequired AbsenceSemantics = "required"
)

// Valid reports whether the observation declares a known absence policy.
func (a AbsenceSemantics) Valid() bool {
	switch a {
	case AbsenceZeroDefault, AbsenceExplicitZeroDistinct, AbsenceRequired:
		return true
	}
	return false
}
