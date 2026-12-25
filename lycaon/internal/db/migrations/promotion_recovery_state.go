package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed promotion_recovery_state.sql
var promotionRecoveryStateSQL []byte

//go:embed promotion_recovery_state.go
var promotionRecoveryStateImplementation []byte

var promotionErrorTextRetirement = Retirement{
	Table:  "project_promotions",
	Column: "last_error",
	Discard: "error text of a stopped promotion step; startup runs every open promotion again, " +
		"and a step that stops again records its recovery code",
}

// PromotionRecoveryState records whether a committed promotion already renamed
// its draft out of place, and a typed code in place of a stopped step's error text.
func PromotionRecoveryState() Part {
	add := sqlPart(promotionRecoveryStateSQL, recoveryStorageWriteBytes)
	return Part{
		Source: append(append([]byte(nil), promotionRecoveryStateSQL...), promotionRecoveryStateImplementation...),
		Writes: add.Writes,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if err := add.Apply(ctx, tx); err != nil {
				return err
			}
			return DropReleased(ctx, tx, "source-manifests-and-command-records", promotionErrorTextRetirement)
		},
	}
}
