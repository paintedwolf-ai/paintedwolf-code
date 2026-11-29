package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
)

const (
	recoveryFormatTargetShape = "0008db96346def4c09f4420ff55624f6890d1c5b050b278e95f7c4f4bc6ac511"
	recoveryFormatChecksum    = "8e2729a84d8c2854b55a89011a63c9329daae37e6015f3d75a8076104178b58d"
	recoveryStorageWriteBytes = 1 << 20
)

//go:embed recovery_format.sql
var recoveryFormatSQL []byte

//go:embed recovery_format_ask_latch.sql
var recoveryFormatAskLatchSQL []byte

//go:embed recovery_format_window_coverage.sql
var recoveryFormatWindowCoverageSQL []byte

//go:embed recovery_format.go
var recoveryFormatSourceCode []byte

// RecoveryFormatSource identifies the frozen 1.0.3-rc2 archive before sealing.
func RecoveryFormatSource() Baseline {
	return Baseline{Revision: 5, Shape: "16a84cf618f8a79c463a703418068a284f9455e8d14d9b90d1f634bc5da5f6d5"}
}

// ComposedRecoveryFormatSource identifies the composed revision 5 produced by
// the released route before the recovery-format marker is installed.
func ComposedRecoveryFormatSource() Baseline {
	return Baseline{Revision: 5, Shape: "540563389eb86f17e9cae79710c77076e9be5730b054b49217d87968f5ce3e7c"}
}

// WithRecoveryFormat admits the exact RC and milestone shapes. Every accepted
// route reaches the sealed physical schema before a writer can open the store.
func (r *Registry) WithRecoveryFormat(target Baseline) (*Registry, error) {
	if r.current != ComposedRecoveryFormatSource() || target != (Baseline{Revision: 5, Shape: recoveryFormatTargetShape}) ||
		fmt.Sprintf("%x", sha256.Sum256(recoveryFormatSQL)) != recoveryFormatChecksum {
		return nil, fmt.Errorf("unrecognized recovery storage format route")
	}
	unsealed := RecoveryFormatSource()
	sealed := Baseline{Revision: 5, Shape: "264f7c5506b3cba98950ab66893b7df1c6abe4c476577d7bd12c3b40ea01d316"}
	priorMilestone := Baseline{Revision: 5, Shape: "7e46fe7aec6166d625259a5b5e0de4528203dd725c494902878a9621452803d6"}
	seal := formatSQL(recoveryFormatSQL, recoveryStorageWriteBytes)
	milestone := []Part{
		frozenRCProgressRows(), frozenRCWindowCoverage(), formatSQL(recoveryFormatAskLatchSQL, recoveryStorageWriteBytes),
		Watches(), WorktreeInventory(), WorktreeChatUsage(), HomeStarts(), CommandCompletions(), CompletionCues(), ScratchNames(),
	}
	out := *r
	out.current = target
	out.formatSteps = map[Baseline]Step{
		r.current:      formatStep("sealed-recovery-storage", r.current, target, seal),
		unsealed:       formatStep("compose-and-seal-rc-recovery", unsealed, target, append(milestone, seal)...),
		sealed:         formatStep("compose-sealed-rc-recovery", sealed, target, milestone...),
		priorMilestone: formatStep("seal-milestone-recovery", priorMilestone, target, ScratchNames(), seal),
	}
	return &out, nil
}

func formatStep(id string, from, to Baseline, parts ...Part) Step {
	step := composeStep(Step{ID: id, From: from, To: to}, parts...)
	step.Checksum = fmt.Sprintf("%x", sha256.Sum256(step.Source))
	return step
}

func formatSQL(source []byte, writeBytes uint64) Part {
	return Part{
		Source: source,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(source))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return writeBytes, nil },
	}
}

func frozenRCProgressRows() Part {
	return Part{
		Source: append(append(append([]byte(nil), sessionProgressRowsSource...), sessionProgressRowTablesSQL...), recoveryFormatSourceCode...),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			// Keep the existing document version and convert text to the
			// current ordered row identities. UUIDs were specific to RC clients.
			if err := backfillProgressRows(ctx, tx); err != nil {
				return err
			}
			if err := DropReleased(ctx, tx, "source-manifests-and-command-records", sessionProgressContentRetirement); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `ALTER TABLE session_progress DROP COLUMN item_ids_json`)
			return err
		},
	}
}

func frozenRCWindowCoverage() Part {
	coverage := CommandWindowCoverage()
	return Part{
		Source: append(append(append([]byte(nil), coverage.Source...), recoveryFormatWindowCoverageSQL...), recoveryFormatSourceCode...),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE source_command_window_coverage RENAME TO rc_window_coverage`); err != nil {
				return err
			}
			if err := coverage.Apply(ctx, tx); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, string(recoveryFormatWindowCoverageSQL))
			return err
		},
	}
}
