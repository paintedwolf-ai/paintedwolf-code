package records_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// A dependency finding names its package, says whether its file still has the
// scanned bytes, and leads to the project's own requirements only while it does.
func TestDependencyFindingsLeadToRequirements(t *testing.T) {
	root := t.TempDir()
	const manifest = "module example.org/shop\n\nrequire example.org/lib v1.2.3\n"
	const lock = `{"lockfileVersion": 3, "packages": {
 "": {"dependencies": {"left": "^1.0.0"}},
 "node_modules/left": {"version": "1.0.0", "dependencies": {"shared": "^1.0.0"}},
 "node_modules/shared": {"version": "1.0.0"}}}`
	scanned := map[string]string{"go.mod": manifest, "package-lock.json": lock, "old/package-lock.json": `{"lockfileVersion": 1}`}
	write := func(path, text string) {
		t.Helper()
		file := filepath.Join(root, path)
		testutil.FailErr(t, "folder", os.MkdirAll(filepath.Dir(file), 0o750))
		testutil.FailErr(t, path, os.WriteFile(file, []byte(text), 0o600))
	}
	for path, text := range scanned {
		write(path, text)
	}
	finding := func(id, path, system, name, version string) api.SecurityFinding {
		f := scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID: "osv", ToolName: "osv", RuleID: "osv:" + id, Level: api.FindingLevelHigh, Message: id, Kind: api.FindingKindSCA,
			Locations: []api.SecurityFindingLocation{{URI: path}},
			Advisory:  &api.AdvisoryRef{OSVID: id, Package: &api.AdvisoryPackageRef{Ecosystem: system, Name: name, Version: version}},
		})
		f.Fingerprints.Primary = id
		return f
	}
	scan := api.CodeScan{ID: "scan-1", AssessmentID: "pass-1", CanonicalPath: root, ScannerID: "osv", Status: api.CodeScanStatusComplete, SourceSnapshotID: "snap-1", FindingsCount: 3, Findings: []api.SecurityFinding{
		finding("go", "go.mod", "go", "example.org/lib", "1.2.3"),
		finding("locked", "package-lock.json", "npm", "shared", "1.0.0"),
		finding("unread", "old/package-lock.json", "npm", "shared", "1.0.0"),
	}}
	provider := &scanrecords.Provider{
		Coordinator: &stubCoordinator{scans: map[string]api.CodeScan{"scan-1": scan}},
		Passes: &stubPassStore{
			passes: []scanbase.PassRecord{{
				PassID: "pass-1", ProjectID: "p", HasFrozenRoots: true, State: "settled", Complete: true,
				RequiredRoots: []scanbase.RequiredRoot{{RootID: "r", Incarnation: "i", ProjectID: "p", CanonicalPath: root}},
			}},
			passScans: map[string][]api.CodeScan{"pass-1": {scan}},
		},
		ScannedDigest: func(_ context.Context, _, _, path string) string { return textfile.StringSHA256(scanned[path]) },
	}
	readers := &recordrelations.Readers{}
	provider.BindRoot(readers, scanrecords.RootScope{Readable: allPaths, ProjectID: "p", RootID: "r", RootIncarnation: "i", CanonicalPath: root, Audience: "a",
		CurrentFile: func(_ context.Context, path string) (string, string, error) {
			body, err := os.ReadFile(filepath.Join(root, path))
			return string(body), textfile.SHA256(body), err
		},
	}, "s")
	ask := func(what, sql, want string) {
		t.Helper()
		got, err := runSQL(t.Context(), readers, false, sql)
		testutil.FailErr(t, what, err)
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", what, got, want)
		}
	}
	const packages = "SELECT rule_id, ecosystem, package_name, package_version, line IS NULL, artifact_current FROM scan_findings ORDER BY rule_id"
	const requirements = "SELECT fingerprint, requirement, version FROM finding_requirements ORDER BY 1, 2"
	ask("packages", packages, "osv:go|go|example.org/lib|1.2.3|1|1\nosv:locked|npm|shared|1.0.0|1|1\nosv:unread|npm|shared|1.0.0|1|1")
	ask("requirements", requirements, "locked|left|1.0.0")
	_, gaps, err := readers.FindingRequirements(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "requirements", err)
	if len(gaps) != 1 || gaps[0] != (recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: "old/package-lock.json", Count: 1}) {
		t.Errorf("gaps = %+v", gaps)
	}

	// A change between the two reads of one join affects only the next statement.
	ctx := recordrelations.WithStatementScope(t.Context())
	defer recordrelations.StatementScopeFrom(ctx).Close()
	_, _, err = readers.ScanFindings(ctx, recordrelations.Request{})
	testutil.FailErr(t, "pin findings", err)
	write("go.mod", "// A line above it.\n"+manifest)
	write("package-lock.json", lock+"\n")
	testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, "old/package-lock.json")))
	pinned, _, err := readers.FindingRequirements(ctx, recordrelations.Request{})
	testutil.FailErr(t, "requirements of the pinned files", err)
	if len(pinned) != 1 || pinned[0].Requirement != "left" {
		t.Errorf("requirements changed inside the statement: %v", pinned)
	}
	ask("changed files", packages, "osv:go|go|example.org/lib|1.2.3|1|0\nosv:locked|npm|shared|1.0.0|1|0\nosv:unread|npm|shared|1.0.0|1|0")
	ask("requirements of a changed file", requirements, "")

	provider.ScannedDigest = func(context.Context, string, string, string) string { return "" }
	ask("scanned bytes that are no longer known", "SELECT count(*) FROM scan_findings WHERE artifact_current IS NULL", "3")
	write("package-lock.json", lock)
	store := provider.Passes.(*stubPassStore)
	provider.ScannedDigest = func(_ context.Context, revision, _, path string) string {
		if revision == "snap-1" {
			return textfile.StringSHA256(scanned[path])
		}
		return ""
	}
	known, lost := scan, scan
	known.Findings = []api.SecurityFinding{scan.Findings[1], finding("absent", "package-lock.json", "npm", "absent", "1")}
	known.FindingsCount = len(known.Findings)
	lost.ID, lost.SourceSnapshotID = "scan-2", "snap-2"
	lost.Findings, lost.FindingsCount = []api.SecurityFinding{scan.Findings[1]}, 1
	for range 2 {
		scans := []api.CodeScan{known, lost}
		for range 2 {
			store.passScans["pass-1"] = scans
			ask("neither missing package nor missing snapshot hides another finding", "SELECT scan_id, fingerprint, requirement FROM finding_requirements", "scan-1|locked|left")
			_, gaps, err := readers.FindingRequirements(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "gaps in the requirements", err)
			var missing int64
			for _, gap := range gaps {
				if gap.Reason == recordrelations.ReasonUnreadable && gap.Subject == "package-lock.json" {
					missing += gap.Count
				}
			}
			if missing != 2 {
				t.Errorf("want two missing findings, got %v", gaps)
			}
			slices.Reverse(scans)
		}
		slices.Reverse(known.Findings)
	}
}
