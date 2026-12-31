package forbiddencalls

import "github.com/lycaon/lycaon/test/contract/invariants"

var scanSnapshotFixtures = []invariants.Invariant{{
	Name:  "scan-snapshot-fixtures-own-watcher-lifetime",
	Claim: "Scans receive a snapshot store. Tests create it through the fixture that owns the watcher lifetime.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/sourcesnapshot", "New"),
		invariants.Func("internal/testutil/snapshottest", "Open"),
	},
	Check: func(r *invariants.Run) {
		constructor := invariants.Identity{Pkg: internalPath + "sourcesnapshot", Name: "New"}
		owned := 0
		for _, f := range r.GoFiles(invariants.AnyGo, "internal/scan", "internal/testutil") {
			if !canName(f, constructor.Pkg) {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				fn := f.EnclosingFunc(ref.Pos)
				if !f.IsTest && f.Dir == "internal/testutil/snapshottest" && ref.Use == invariants.RefCall &&
					fn != nil && invariants.FuncName(fn) == "Open" {
					owned++
					return
				}
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "use the host snapshot store or snapshottest.Open in tests")
			}, constructor)
		}
		r.Expect(owned, "snapshot stores opened by the scan fixture")
	},
}}
