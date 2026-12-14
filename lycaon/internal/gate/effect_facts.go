package gate

// EffectLocation is the value of an authority-misuse decision's effect.location
// fact. Readers switch over these constants and read any other value as
// external.
type EffectLocation string

const (
	EffectLocalMachine   EffectLocation = "local_machine"
	EffectExternalSystem EffectLocation = "external_system"
)

// EffectLocationOf is the location a match's effect reaches.
func EffectLocationOf(external bool) EffectLocation {
	if external {
		return EffectExternalSystem
	}
	return EffectLocalMachine
}

// EffectRecovery is the value of an authority-misuse decision's effect.recovery
// fact. Readers switch over these constants and read any other value as
// unrecoverable.
type EffectRecovery string

const (
	// EffectRecoveryUnknown means the rule does not declare the effect
	// unrecoverable; it does not claim the effect can be undone.
	EffectRecoveryUnknown EffectRecovery = "unknown"
	EffectUnrecoverable   EffectRecovery = "unrecoverable"
)

// EffectRecoveryOf is the recovery a match declares.
func EffectRecoveryOf(unrecoverable bool) EffectRecovery {
	if unrecoverable {
		return EffectUnrecoverable
	}
	return EffectRecoveryUnknown
}
