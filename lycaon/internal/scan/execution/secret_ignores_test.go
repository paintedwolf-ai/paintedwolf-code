package execution

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/projectignore"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanignore "github.com/lycaon/lycaon/internal/scan/ignores"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSecretLedgerReclassifiesWithoutLosingRawFindings(t *testing.T) {
	ctx := t.Context()
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "fixture-scanner", "execution")
	_, err := scanignore.AddIgnoreEntry(root, scanignore.IgnoreEntry{Rule: "fixture-token", Reason: "old scanner decision", Expires: "2000-01-01"})
	testutil.FailErr(t, "write lapsed scanner decision", err)
	finding := findingstest.Finding("fixture-token", api.FindingLevelHigh, "fixture", "a.go", 3)
	finding.Tool.DriverID = "fixture-scanner"
	finding.Properties.Lycaon.Kind = api.FindingKindSecret
	first := ledgerScan(t, store, uuid.NewString(), root, "fixture-scanner", api.ScanTargetFull, api.ScanCoverageComplete, finding)
	first.ExecutionFingerprint = "execution"
	testutil.FailErr(t, "introduce", store.Findings.RecordFindingHistory(ctx, &first, scanbase.FindingHistory{Introduced: []api.SecurityFinding{finding}}, time.Now().UTC()))
	result := &scanoutput.Result{Findings: []api.SecurityFinding{finding}, SecretIdentities: []scanoutput.SecretIdentity{{FindingIndex: 0, ValueFingerprint: "fixture-one"}}}
	testutil.FailErr(t, "record identity", store.Ignores.SaveSecretIdentities(ctx, first.ID, result))
	active := true
	store.Ignores.SecretIgnores = func(context.Context, string) map[string]projectignore.SecretEntry {
		if !active {
			return nil
		}
		return map[string]projectignore.SecretEntry{"fixture-one": {ID: "public-example", Value: "fixture", Reason: "public fixture"}}
	}
	_, err = store.Ignores.SyncIgnores(ctx, root, []string{root})
	testutil.FailErr(t, "apply fixture decision", err)
	if state := ledgerStates(t, store, root)[finding.RuleID]; state != api.FindingLedgerIgnored {
		t.Fatalf("accepted value state=%s", state)
	}
	active = false
	_, err = store.Ignores.SyncIgnores(ctx, root, []string{root})
	testutil.FailErr(t, "revoke fixture decision", err)
	if state, ok := ledgerStates(t, store, root)[finding.RuleID]; !ok || state != api.FindingLedgerOpen {
		t.Fatalf("after withdrawal state = %q (present=%v), want %q", state, ok, api.FindingLedgerOpen)
	}
	active = true
	second := ledgerScan(t, store, uuid.NewString(), root, "fixture-scanner", api.ScanTargetFull, api.ScanCoverageComplete, finding)
	result.SecretIdentities[0].ValueFingerprint = "different-value"
	testutil.FailErr(t, "record changed value", store.Ignores.SaveSecretIdentities(ctx, second.ID, result))
	testutil.FailErr(t, "invalidate", store.Ignores.InvalidateIgnoreDigest(ctx, root))
	_, err = store.Ignores.SyncIgnores(ctx, root, []string{root})
	testutil.FailErr(t, "reclassify changed value", err)
	if state, ok := ledgerStates(t, store, root)[finding.RuleID]; !ok || state != api.FindingLedgerOpen {
		t.Fatalf("after changed value state = %q (present=%v), want %q", state, ok, api.FindingLedgerOpen)
	}
	for _, scanID := range []string{first.ID, second.ID} {
		saved, err := store.Reads.Get(ctx, scanID)
		testutil.FailErr(t, "get raw scan "+scanID, err)
		if saved == nil || len(saved.Findings) != 1 || saved.Findings[0].RuleID != finding.RuleID {
			t.Fatalf("raw findings for %s = %+v, want preserved finding %q", scanID, saved, finding.RuleID)
		}
	}
}
