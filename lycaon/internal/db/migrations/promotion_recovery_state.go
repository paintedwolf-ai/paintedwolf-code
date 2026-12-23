package migrations

import _ "embed"

//go:embed promotion_recovery_state.sql
var promotionRecoveryStateSQL []byte

// PromotionRecoveryState records whether a committed promotion already renamed
// its draft out of place, the typed recovery code for a stopped step, and any
// preserved unowned draft path left after completion.
func PromotionRecoveryState() Part {
	return sqlPart(promotionRecoveryStateSQL, recoveryStorageWriteBytes)
}
