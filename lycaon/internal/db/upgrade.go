package db

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db/migrations"
)

//go:embed released-baselines.json
var releasedBaselinesJSON []byte

// UpgradeSource identifies the held recovery reader and immutable block sharing.
type UpgradeSource struct {
	DB             *sql.DB
	SharedOriginal bool
}

// Before captures recovery data; After records the upgrade commit.
type UpgradeHooks struct {
	Before func(context.Context, UpgradeSource, migrations.Plan) error
	// BeforeCurrentOpen captures application-version recovery using the existing reader.
	BeforeCurrentOpen func(context.Context, *sql.DB, migrations.Plan) error
	After             func(context.Context, migrations.Plan) error
	Progress          func(migrations.Phase)
	rebuildBusy       *rebuildBusyPolicy
}

func schemaRegistry(ctx context.Context) (*migrations.Registry, error) {
	current, err := CurrentBaseline(ctx)
	if err != nil {
		return nil, err
	}
	released, err := ReleasedBaselines()
	if err != nil {
		return nil, err
	}
	return migrations.New(current, released, []migrations.Step{
		migrations.SourceNamespace(), migrations.PresenceAuthenticators(), migrations.ToolResultPaths(), migrations.Revision5(),
	})
}

// ReleasedBaselines lists the schema revisions some released build holds.
// Only release preparation adds to the list.
func ReleasedBaselines() ([]migrations.Released, error) {
	var released []migrations.Released
	if err := json.Unmarshal(releasedBaselinesJSON, &released); err != nil {
		return nil, fmt.Errorf("decode released schemas: %w", err)
	}
	return released, nil
}

// CurrentReleaseRecord is the record release preparation adds to
// released-baselines.json when it seals the current revision.
func CurrentReleaseRecord(ctx context.Context) (migrations.Released, error) {
	registry, err := schemaRegistry(ctx)
	if err != nil {
		return migrations.Released{}, err
	}
	return registry.ReleaseRecord(), nil
}

// CurrentBaseline identifies the fresh-install schema.
func CurrentBaseline(ctx context.Context) (migrations.Baseline, error) {
	digest, err := BaselineShapeDigest(ctx)
	return migrations.Baseline{Revision: SchemaVersion, Shape: digest}, err
}

func inspectSchema(ctx context.Context, database migrations.DBTX) (migrations.Baseline, error) {
	revision, err := ReadUserVersion(ctx, database)
	if err != nil {
		return migrations.Baseline{}, err
	}
	digest, err := ShapeDigest(ctx, database)
	return migrations.Baseline{Revision: revision, Shape: digest}, err
}

// PlanSchemaUpgrade validates claimed archive identity; staged bytes must still be inspected.
func PlanSchemaUpgrade(ctx context.Context, source migrations.Baseline) (migrations.Plan, error) {
	registry, err := schemaRegistry(ctx)
	if err != nil {
		return migrations.Plan{}, err
	}
	return registry.Plan(source)
}

// PlanUpgrade checks the bytes and migration ledger before returning a complete route.
func PlanUpgrade(ctx context.Context, database DBTX) (migrations.Plan, error) {
	registry, err := schemaRegistry(ctx)
	if err != nil {
		return migrations.Plan{}, err
	}
	return planUpgrade(ctx, database, registry)
}

func planUpgrade(ctx context.Context, database DBTX, registry *migrations.Registry) (migrations.Plan, error) {
	source, err := inspectSchema(ctx, database)
	if err != nil {
		return migrations.Plan{}, err
	}
	plan, err := registry.Plan(source)
	if err != nil {
		if errors.Is(err, migrations.ErrUnsupported) {
			return plan, storeIncompatibleWithCause(RecoveryReasonSchemaMismatch, source.Revision, err)
		}
		return plan, err
	}
	if err := registry.CheckLedger(ctx, database, source.Revision); err != nil {
		return plan, classifyLedgerFailure(err, source.Revision)
	}
	return plan, nil
}

func classifyLedgerFailure(err error, revision int) error {
	if errors.Is(err, migrations.ErrLedgerMismatch) {
		return storeIncompatibleWithCause(RecoveryReasonSchemaMismatch, revision, err)
	}
	classified := ClassifyStoreFailure(err)
	var failure *StoreIncompatibleError
	if errors.As(classified, &failure) && failure.StoreSchemaVersion == 0 {
		result := *failure
		result.StoreSchemaVersion = revision
		return &result
	}
	return classified
}

// UpgradeStaged upgrades only a caller-owned extracted database, before restore publication.
// The original archive and live installation remain the caller's recovery material.
func UpgradeStaged(ctx context.Context, path string) error {
	if err := upgradeExisting(ctx, path, UpgradeHooks{}, true); err != nil {
		return err
	}
	// Even a current-schema archive may have unaudited secondary indexes.
	// Seal the obligation into the staged bytes before their manifest is updated.
	writer, err := openRetainedUpgradeWriter(ctx, path)
	if err != nil {
		return err
	}
	err = prepareAuditState(ctx, writer, true)
	if err := errors.Join(err, writer.Close()); err != nil {
		return err
	}
	return sealRebuiltStore(ctx, path)
}

func upgradeExisting(ctx context.Context, path string, hooks UpgradeHooks, staged bool) (err error) {
	registry, err := schemaRegistry(ctx)
	if err != nil {
		return err
	}
	return upgradeExistingUsing(ctx, path, hooks, staged, registry)
}

func upgradeExistingUsing(ctx context.Context, path string, hooks UpgradeHooks, staged bool, registry *migrations.Registry) (err error) {
	if err := ResumeStoreUpgrade(path); err != nil {
		return err
	}
	// Tighten before OpenReadOnly so no SQLite connection is live during fd-based checks.
	if err := tightenStoreFileModes(path, true); err != nil {
		return ClassifyStoreFailure(err)
	}
	if hooks.Progress != nil {
		hooks.Progress(migrations.Inspecting)
		defer func() {
			if err != nil {
				hooks.Progress(migrations.Failed)
			}
		}()
	}
	reader, err := OpenReadOnly(ctx, path)
	if err != nil {
		return ClassifyStoreFailure(err)
	}
	defer func() { _ = reader.Close() }()
	plan, err := planUpgrade(ctx, reader, registry)
	if err != nil {
		return ClassifyStoreFailure(err)
	}
	// Recorded damage is refused before any scan, capture, or migration.
	if err := prepareIntegrity(ctx, reader); err != nil {
		return err
	}
	if !plan.Required() {
		if staged {
			return validateUpgradeStructure(ctx, reader)
		}
		if hooks.BeforeCurrentOpen != nil {
			return hooks.BeforeCurrentOpen(ctx, reader, plan)
		}
		return nil
	}
	if err := refuseRecordedUpgradeDamage(ctx, reader); err != nil {
		return err
	}
	if plan.CopyPlan() != nil {
		if err := upgradeRetained(ctx, path, reader, plan, hooks, staged, registry); err != nil {
			return classifyUpgradeFailure(err, plan.Source.Revision)
		}
		if hooks.After != nil {
			return hooks.After(ctx, plan)
		}
		return nil
	}
	if !staged {
		if hooks.Before == nil {
			return storeIncompatible(RecoveryReasonSchemaMismatch, plan.Source.Revision, "schema upgrade requires installation recovery capture")
		}
		if hooks.Progress != nil {
			hooks.Progress(migrations.Snapshotting)
		}
		if err := hooks.Before(ctx, UpgradeSource{DB: reader}, plan); err != nil {
			return upgradeOperationError(err, RecoveryReasonStorageUnavailable, plan.Source.Revision, "capture upgrade recovery")
		}
	}
	if err := executeUpgrade(ctx, path, plan, hooks.Progress, registry); err != nil {
		return classifyUpgradeFailure(err, plan.Source.Revision)
	}
	if hooks.After != nil {
		if err := hooks.After(ctx, plan); err != nil {
			return upgradeOperationError(err, RecoveryReasonStorageUnavailable, plan.Target.Revision, "record upgrade commit")
		}
	}
	return nil
}

func classifyUpgradeFailure(err error, revision int) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, migrations.ErrIntegrity) {
		return storeIncompatibleWithCause(RecoveryReasonIntegrityFailed, revision, err)
	}
	if errors.Is(err, migrations.ErrLedgerMismatch) || errors.Is(err, migrations.ErrUnsupported) {
		return storeIncompatibleWithCause(RecoveryReasonSchemaMismatch, revision, err)
	}
	var damaged *StoreIncompatibleError
	if classified := integrityCheckError(err, "migrate store"); errors.As(classified, &damaged) {
		return classified
	}
	// Preserve operational causes for the open boundary's shared classifier.
	return fmt.Errorf("migrate store: %w", err)
}

func executeUpgrade(ctx context.Context, path string, plan migrations.Plan, progress func(migrations.Phase), registry *migrations.Registry) error {
	writer, err := openWriter(ctx, path, StoreOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = writer.Close() }()
	return registry.Execute(ctx, writer, plan, inspectSchema, progress)
}

func upgradeOperationError(err error, fallback RecoveryReason, revision int, operation string) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	classified := ClassifyStoreFailure(err)
	var failure *StoreIncompatibleError
	if errors.As(classified, &failure) {
		result := *failure
		if result.StoreSchemaVersion == 0 {
			result.StoreSchemaVersion = revision
		}
		return &result
	}
	return storeIncompatible(fallback, revision, fmt.Sprintf("%s: %v", operation, err))
}

// A pending audit is work to complete, not evidence that the source is damaged.
// Whole-file verification runs against the migrated state before commit.
func refuseRecordedUpgradeDamage(ctx context.Context, reader *sql.DB) error {
	var value string
	err := reader.QueryRowContext(ctx, `SELECT value FROM store_meta WHERE key = ?`, integrityAuditFailedMetaKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if value != "" && value != "integrity audit pending" {
		version, detail := readVersionForIncompatible(ctx, reader, value)
		return storeIncompatible(RecoveryReasonIntegrityFailed, version, detail)
	}
	return nil
}
