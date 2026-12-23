package migrations

import _ "embed"

//go:embed promotion_recovery_state.sql
var promotionRecoveryStateSQL []byte

// PromotionRecoveryState records whether a committed promotion already renamed
// its draft out of place, and a typed code in place of a stopped step's error text.
func PromotionRecoveryState() Part {
	return sqlPart(promotionRecoveryStateSQL, recoveryStorageWriteBytes)
}
