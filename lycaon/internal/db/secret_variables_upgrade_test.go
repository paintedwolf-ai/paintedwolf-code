package db

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSecretVariablesMigrationBackfillsPopulatedStoreAndMatchesFreshShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)

	// Seed managed_secrets in the released revision-4 store before upgrading
	// through main (progress-verification) into secret-variables.
	const (
		secA = "11111111-1111-4111-8111-111111111111"
		secB = "22222222-2222-4222-8222-222222222222"
		secC = "33333333-3333-4333-8333-333333333333"
		jarD = "44444444-4444-4444-8444-444444444444"
		ts   = "2026-01-01T00:00:00.000000000Z"
	)
	_, err := source.ExecContext(t.Context(), `
		INSERT INTO managed_secrets(
			id, project_id, chat_session_id, created_by_session_id, created_by_person_id,
			scope, name, purpose, origin, format, entropy_bits, operation_id, created_at
		) VALUES
			(?, 'fixture-project', NULL, NULL, (SELECT id FROM people WHERE role='owner'),
			 'project', 'Grafana admin password', 'dashboard admin', 'settings_entered', NULL, NULL, 'op-b', ?),
			(?, 'fixture-project', NULL, NULL, (SELECT id FROM people WHERE role='owner'),
			 'project', 'Grafana admin password', 'dashboard admin 2', 'settings_entered', NULL, NULL, 'op-a', ?),
			(?, 'fixture-project', 'fixture-session', 'fixture-session', NULL,
			 'chat', '!!!', 'punctuation only', 'generated', 'base64url', 256, 'op-c', ?),
			(?, 'fixture-project', 'fixture-session', 'fixture-session', NULL,
			 'chat', 'session cookies', 'cookies', 'cookie_jar', NULL, NULL, 'op-d', ?);
	`, secB, ts, secA, ts, secC, ts, jarD, ts)
	testutil.FailErr(t, "seed managed_secrets", err)
	testutil.FailErr(t, "close released store", source.Close())

	// Upgrade through Revision5 -> progress-verification -> secret-variables, then reopen.
	testutil.FailErr(t, "upgrade staged", UpgradeStaged(t.Context(), path))
	testutil.FailErr(t, "reopen upgrade staged", UpgradeStaged(t.Context(), path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()

	// Verify exact equality with the fresh schema shape.
	diff, err := BaselineShapeDiff(t.Context(), upgraded)
	testutil.FailErr(t, "baseline shape diff", err)
	if len(diff) != 0 {
		t.Fatalf("upgraded schema differs from fresh shape: %v", diff)
	}

	// Verify deterministic derivation with created_at tie-broken by id ASC (secA < secB),
	// punctuation-only fallback to SECRET, and cookie jar left empty.
	want := map[string]string{
		secA: "GRAFANA_ADMIN_PASSWORD",
		secB: "GRAFANA_ADMIN_PASSWORD_2",
		secC: "SECRET",
		jarD: "",
	}
	for id, wantVar := range want {
		var got string
		testutil.FailErr(t, "read backfilled variable "+id, upgraded.QueryRowContext(t.Context(), `SELECT variable FROM managed_secrets WHERE id = ?`, id).Scan(&got))
		if got != wantVar {
			t.Errorf("secret %s variable = %q, want %q", id, got, wantVar)
		}
	}

	// Verify both partial unique indexes exist and enforce project-scope uniqueness even with NULL chat_session_id.
	_, dupErr := upgraded.ExecContext(t.Context(), `
		INSERT INTO managed_secrets(
			id, project_id, chat_session_id, created_by_session_id, created_by_person_id,
			scope, name, purpose, origin, format, entropy_bits, operation_id, created_at, variable
		) VALUES (
			'55555555-5555-4555-8555-555555555555', 'fixture-project', NULL, NULL,
			(SELECT id FROM people WHERE role='owner'),
			'project', 'Duplicate', 'dup test', 'settings_entered', NULL, NULL, 'op-dup', ?, 'GRAFANA_ADMIN_PASSWORD'
		)`, ts)
	if dupErr == nil {
		t.Fatal("expected unique index violation for duplicate project-scope variable")
	}

	// Reopen through the production Open path.
	reopened, err := Open(path)
	testutil.FailErr(t, "reopen migrated store", err)
	testutil.FailErr(t, "close reopened store", reopened.Close())

	// Also verify fresh install via Open.
	freshPath := filepath.Join(t.TempDir(), "fresh.db")
	fresh, err := Open(freshPath)
	testutil.FailErr(t, "open fresh store", err)
	testutil.FailErr(t, "close fresh store", fresh.Close())
}

func TestSecretVariablesMigrationFromHistoricalPreFeatureMainStore(t *testing.T) {
	// Construct a pre-feature main store (Revision5 + progress-verification,
	// without managed_secrets.variable) and verify upgrading directly into
	// secret-variables matches the fresh shape and backfills deterministically.
	path := filepath.Join(t.TempDir(), "pre-feature-main.db")
	source := releasedRevision4Store(t, path)
	testutil.FailErr(t, "close rev4 source", source.Close())

	prevBaseline := migrations.Baseline{
		Revision: 5,
		Shape:    "08f4fd44abb9a8f5b415abb7be514907da02647c43ad9ca59928174c0356dc5b",
	}
	var released []migrations.Baseline
	testutil.FailErr(t, "decode released baselines", json.Unmarshal(releasedBaselinesJSON, &released))
	resultPaths := migrations.ToolResultPaths()
	prevSteps := []migrations.Step{
		migrations.SourceNamespace(), migrations.PresenceAuthenticators(resultPaths.From), resultPaths,
		migrations.Revision5(migrations.ComposedRecoveryFormatSource()),
	}
	prevReg, err := migrations.New(migrations.ComposedRecoveryFormatSource(), released, prevSteps)
	testutil.FailErr(t, "build base registry", err)
	prevReg, err = prevReg.WithProgressVerification(prevBaseline)
	testutil.FailErr(t, "with progress verification", err)

	// Upgrade the revision-4 store to the exact pre-feature main shape.
	raw, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open rev4 for pre-feature upgrade", err)
	plan, err := planUpgrade(t.Context(), raw, prevReg)
	testutil.FailErr(t, "plan pre-feature main upgrade", err)
	testutil.FailErr(t, "close rev4 reader", raw.Close())
	testutil.FailErr(t, "execute pre-feature main upgrade", executeUpgrade(t.Context(), path, plan, nil, prevReg))

	raw, err = sql.Open("sqlite", path)
	testutil.FailErr(t, "open pre-feature main store", err)

	// Seed managed_secrets on the pre-feature main store (including a reserved label "Path").
	const (
		secA = "aaaaaaaa-1111-4111-8111-111111111111"
		secB = "bbbbbbbb-2222-4222-8222-222222222222"
		secR = "cccccccc-3333-4333-8333-333333333333"
		secG = "eeeeeeee-5555-4555-8555-555555555555"
		jarD = "dddddddd-4444-4444-8444-444444444444"
		ts   = "2026-01-01T00:00:00.000000000Z"
	)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO managed_secrets(
			id, project_id, chat_session_id, created_by_session_id, created_by_person_id,
			scope, name, purpose, origin, format, entropy_bits, operation_id, created_at
		) VALUES
			(?, 'fixture-project', NULL, NULL, (SELECT id FROM people WHERE role='owner'),
			 'project', 'Grafana admin password', 'dashboard admin', 'settings_entered', NULL, NULL, 'hist-a', ?),
			(?, 'fixture-project', NULL, NULL, (SELECT id FROM people WHERE role='owner'),
			 'project', 'Grafana admin password', 'dashboard admin 2', 'settings_entered', NULL, NULL, 'hist-b', ?),
			(?, 'fixture-project', NULL, NULL, (SELECT id FROM people WHERE role='owner'),
			 'project', 'Path', 'reserved label collision', 'settings_entered', NULL, NULL, 'hist-r', ?),
			(?, 'fixture-project', NULL, NULL, (SELECT id FROM people WHERE role='owner'),
			 'project', 'Git password', 'user git credential', 'settings_entered', NULL, NULL, 'hist-g', ?),
			(?, 'fixture-project', 'fixture-session', 'fixture-session', NULL,
			 'chat', 'session cookies', 'cookies', 'cookie_jar', NULL, NULL, 'hist-d', ?);
	`, secA, ts, secB, ts, secR, ts, secG, ts, jarD, ts)
	testutil.FailErr(t, "seed pre-feature main secrets", err)
	testutil.FailErr(t, "close pre-feature main store", raw.Close())

	// Upgrade directly from pre-feature main into secret-variables via production UpgradeStaged.
	testutil.FailErr(t, "upgrade staged from pre-feature main", UpgradeStaged(t.Context(), path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()

	diff, err := BaselineShapeDiff(t.Context(), upgraded)
	testutil.FailErr(t, "baseline shape diff", err)
	if len(diff) != 0 {
		t.Fatalf("upgraded pre-feature main differs from fresh shape: %v", diff)
	}

	want := map[string]string{
		secA: "GRAFANA_ADMIN_PASSWORD",
		secB: "GRAFANA_ADMIN_PASSWORD_2",
		secR: "PATH_2",
		secG: "GIT_PASSWORD",
		jarD: "",
	}
	for id, wantVar := range want {
		var got string
		testutil.FailErr(t, "read backfilled variable "+id, upgraded.QueryRowContext(t.Context(), `SELECT variable FROM managed_secrets WHERE id = ?`, id).Scan(&got))
		if got != wantVar {
			t.Errorf("secret %s variable = %q, want %q", id, got, wantVar)
		}
	}

	var integrity string
	testutil.FailErr(t, "integrity check", upgraded.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity))
	if integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, want ok", integrity)
	}
}

func TestSecretVariablesMigrationRejectsMismatchedDestination(t *testing.T) {
	var released []migrations.Baseline
	testutil.FailErr(t, "decode released baselines", json.Unmarshal(releasedBaselinesJSON, &released))
	resultPaths := migrations.ToolResultPaths()
	steps := []migrations.Step{
		migrations.SourceNamespace(), migrations.PresenceAuthenticators(resultPaths.From), resultPaths,
		migrations.Revision5(migrations.ComposedRecoveryFormatSource()),
	}
	baseReg, err := migrations.New(migrations.ComposedRecoveryFormatSource(), released, steps)
	testutil.FailErr(t, "build base registry", err)

	for _, bad := range []migrations.Baseline{
		{Revision: 5, Shape: "0000000000000000000000000000000000000000000000000000000000000000"},
		{Revision: 6, Shape: "44499f5760a2548dfa57b5c1c50735ecc55d764a11f2d22cd59021f9741e3f98"},
	} {
		if _, err := baseReg.WithSecretVariables(bad); err == nil {
			t.Fatalf("WithSecretVariables(%+v) succeeded, want error for mismatched destination", bad)
		}
	}
}
