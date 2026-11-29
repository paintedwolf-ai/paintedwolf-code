package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed recovery_format.sql
var recoveryFormatSQL []byte

// RecoveryFormatSource identifies the exact 1.0.3-rc2 archive shape that
// predates sealed prompt and editor writes. It is not a released revision.
func RecoveryFormatSource() Baseline {
	return Baseline{Revision: 5, Shape: "16a84cf618f8a79c463a703418068a284f9455e8d14d9b90d1f634bc5da5f6d5"}
}

const recoveryFormatTargetShape = "264f7c5506b3cba98950ab66893b7df1c6abe4c476577d7bd12c3b40ea01d316"
const recoveryFormatChecksum = "8e2729a84d8c2854b55a89011a63c9329daae37e6015f3d75a8076104178b58d"

// WithRecoveryFormat appends the exact within-revision RC transition after
// the existing released route, preserving its recorded checksums.
func (r *Registry) WithRecoveryFormat(target Baseline) (*Registry, error) {
	if r.current != RecoveryFormatSource() || target != (Baseline{Revision: 5, Shape: recoveryFormatTargetShape}) || fmt.Sprintf("%x", sha256.Sum256(recoveryFormatSQL)) != recoveryFormatChecksum {
		return nil, fmt.Errorf("unrecognized recovery storage format route")
	}
	step := Step{ID: "sealed-recovery-storage", From: r.current, To: target, Source: recoveryFormatSQL, Checksum: recoveryFormatChecksum,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(recoveryFormatSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 1 << 20, nil }}
	out := *r
	out.current = target
	out.currentFormat = &step
	return &out, nil
}
