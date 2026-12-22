package records_test

import (
	"testing"

	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
)

// TestF16ReferencePassModelAndProjectWideGates exercises R112 (two-root pass,
// partial/withheld scope, agent-aggregate rejection) and R122 (pass identity,
// frozen required roots across detach/rewind) against an independent reference
// pass model.
func TestF16ReferencePassModelAndProjectWideGates(t *testing.T) {
	pass := scanrecords.PassRecord{
		PassID:    "pass-2",
		StartedAt: "2026-12-22T00:05:00Z",
		RequiredRoots: []scanrecords.RequiredRoot{
			{RootID: "root-a", Incarnation: "inc-a1"},
			{RootID: "root-b", Incarnation: "inc-b1"},
		},
		State:    "settled",
		Complete: true,
	}
	mint := func(rootID, inc string, complete, withheld, subtotal bool) scanrecords.Proof {
		p := scanrecords.Proof{
			Audience:          "coordinator",
			PassID:            "pass-2",
			RootID:            rootID,
			RootIncarnation:   inc,
			BaselineScanID:    "scan-base",
			InventoryRevision: "rev-1",
			ScopeComplete:     complete,
			Withheld:          withheld,
			IsSubtotal:        subtotal,
		}
		p.Digest = scanrecords.ComputeProofDigest(p)
		return p
	}

	proofA := mint("root-a", "inc-a1", true, false, false)
	proofB := mint("root-b", "inc-b1", true, false, false)

	// Both required roots present, complete, unwithheld -> gate satisfied.
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA, proofB}, "coordinator", "scan-base", "rev-1"); err != nil {
		t.Fatalf("valid two-root pass rejected: %v", err)
	}

	// Control 1 (R112): missing one root's proof fails the project-wide gate.
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA}, "coordinator", "scan-base", "rev-1"); err == nil {
		t.Fatal("control failed: gate accepted with root-b proof missing")
	}

	// Control 2 (R112): withheld root proof fails even when both roots are listed.
	withheldB := mint("root-b", "inc-b1", true, true, true)
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA, withheldB}, "coordinator", "scan-base", "rev-1"); err == nil {
		t.Fatal("control failed: gate accepted withheld proof")
	}

	// Control 3 (R112): partial coverage proof fails.
	partialB := mint("root-b", "inc-b1", false, false, true)
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA, partialB}, "coordinator", "scan-base", "rev-1"); err == nil {
		t.Fatal("control failed: gate accepted partial coverage proof")
	}

	// Control 4 (R112): agent-written aggregate without host proof digest fails.
	fakeB := proofB
	fakeB.Digest = "agent-summed-subtotal"
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA, fakeB}, "coordinator", "scan-base", "rev-1"); err == nil {
		t.Fatal("control failed: gate accepted forged/agent-computed proof")
	}

	// Control 5 (R112/R122): rewind (incarnation change) or audience/revision mismatch fails.
	rewoundB := mint("root-b", "inc-b2", true, false, false)
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA, rewoundB}, "coordinator", "scan-base", "rev-1"); err == nil {
		t.Fatal("control failed: gate accepted proof after root incarnation rewind")
	}
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA, proofB}, "worker", "scan-base", "rev-1"); err == nil {
		t.Fatal("control failed: gate accepted proof for wrong audience")
	}
	if err := scanrecords.VerifyProjectWideGate(pass, []scanrecords.Proof{proofA, proofB}, "coordinator", "scan-base", "rev-2"); err == nil {
		t.Fatal("control failed: gate accepted proof after inventory revision moved")
	}
}
