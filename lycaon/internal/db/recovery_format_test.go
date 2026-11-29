package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecoveryFormatFencesEarlierRCWithoutChangingItsArchive(t *testing.T) {
	ctx := t.Context()
	input := filepath.Join(corpusDir(), "1.0.3-rc2", "store.db")
	original, err := os.ReadFile(input)
	testutil.FailErr(t, "read frozen RC store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy RC store", os.WriteFile(path, original, 0600))
	old := migrations.RecoveryFormatSource()
	plan, err := PlanSchemaUpgrade(ctx, old)
	testutil.FailErr(t, "plan exact RC archive", err)
	if !plan.Required() || plan.Target.Revision != old.Revision || plan.Target.Shape == old.Shape {
		t.Fatal("RC route must change just the format at revision 5")
	}
	testutil.FailErr(t, "upgrade copied RC store", UpgradeStaged(ctx, path))
	testutil.FailErr(t, "reopen same-head archive", UpgradeStaged(ctx, path))
	before, err := os.ReadFile(path)
	testutil.FailErr(t, "read upgraded store", err)
	// At its current revision the old registry accepts only this exact prior
	// digest. No older revision can supply a reverse route.
	older, err := migrations.New(old, nil, nil)
	testutil.FailErr(t, "build prior current-shape gate", err)
	err = upgradeExistingUsing(ctx, path, UpgradeHooks{BeforeCurrentOpen: func(context.Context, *sql.DB, migrations.Plan) error {
		t.Fatal("older gate reached capture")
		return nil
	}}, false, older)
	var incompatible *StoreIncompatibleError
	if !errors.As(err, &incompatible) || incompatible.Reason != RecoveryReasonSchemaMismatch {
		t.Fatalf("older gate returned %v", err)
	}
	after, err := os.ReadFile(path)
	testutil.FailErr(t, "read refused store", err)
	if !bytes.Equal(before, after) {
		t.Fatal("older gate modified the upgraded store")
	}
	archive, err := os.ReadFile(input)
	testutil.FailErr(t, "read frozen RC after staging", err)
	if !bytes.Equal(original, archive) {
		t.Fatal("RC archive changed")
	}
}
