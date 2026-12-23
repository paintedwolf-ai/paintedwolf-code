package gate

// EffectLocationOf is the location a match's effect reaches.
func EffectLocationOf(external bool) EffectLocation {
	if external {
		return EffectLocationExternalSystem
	}
	return EffectLocationLocalMachine
}

// EffectRecoveryOf is the recovery a match declares.
func EffectRecoveryOf(unrecoverable bool) EffectRecovery {
	if unrecoverable {
		return EffectRecoveryUnrecoverable
	}
	return EffectRecoveryUnknown
}
