package records_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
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
	scan := answerScan("scan-1", "pass-1", "osv",
		finding("go", "go.mod", "go", "example.org/lib", "1.2.3"),
		finding("locked", "package-lock.json", "npm", "shared", "1.0.0"),
		finding("unread", "old/package-lock.json", "npm", "shared", "1.0.0"),
	)
	provider := answerProvider(nil, answerPass{id: "pass-1", state: "settled", wanted: []string{"osv"}, scans: []api.CodeScan{scan}})
	provider.ScannedDigest = func(_ context.Context, _, _, path string) (string, error) {
		return textfile.StringSHA256(scanned[path]), nil
	}
	reads := map[string]int{}
	readers := &recordrelations.Readers{}
	provider.BindRoot(readers, scanrecords.RootScope{
		Readable: allPaths, ProjectID: "proj-a", RootID: "root-a", RootIncarnation: "inc-1", CanonicalPath: answerRoot, Audience: "coord",
		CurrentFile: func(_ context.Context, path string) (string, string, error) {
			reads[path]++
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
	ask("historical names", "SELECT package_name FROM scan_findings ORDER BY rule_id", "example.org/lib\nshared\nshared")
	if len(reads) != 0 {
		t.Fatalf("listing recorded names opened live files: %v", reads)
	}
	ask("packages", packages, "osv:go|go|example.org/lib|1.2.3|1|1\nosv:locked|npm|shared|1.0.0|1|1\nosv:unread|npm|shared|1.0.0|1|1")
	ask("requirements", requirements, "locked|left|1.0.0")
	_, gaps, err := readers.FindingRequirements(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "requirements", err)
	if len(gaps) != 1 || gaps[0] != (recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: "old/package-lock.json", Count: 1}) {
		t.Errorf("gaps = %+v", gaps)
	}

	// A change between the two reads of one join affects only the next statement.
	clear(reads)
	ctx := recordrelations.WithStatementScope(t.Context())
	defer recordrelations.StatementScopeFrom(ctx).Close()
	_, _, err = readers.ScanFindings(ctx, recordrelations.Request{})
	testutil.FailErr(t, "pin findings", err)
	write("go.mod", "// A line above it.\n"+manifest)
	write("package-lock.json", lock+"\n")
	testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, "old/package-lock.json")))
	pinned, _, err := readers.FindingRequirements(ctx, recordrelations.Request{})
	testutil.FailErr(t, "requirements of the pinned files", err)
	if reads["package-lock.json"] != 1 {
		t.Errorf("per-statement reads = %v", reads)
	}
	if len(pinned) != 1 || pinned[0].Requirement != "left" {
		t.Errorf("requirements changed inside the statement: %v", pinned)
	}
	ask("changed files", packages, "osv:go|go|example.org/lib|1.2.3|1|0\nosv:locked|npm|shared|1.0.0|1|0\nosv:unread|npm|shared|1.0.0|1|0")
	ask("requirements of a changed file", requirements, "")

	// A folder in the file's place cannot be read as the file.
	testutil.FailErr(t, "folder at the file's path", os.Mkdir(filepath.Join(root, "old/package-lock.json"), 0o750))
	asked := recordrelations.Request{Columns: map[string]bool{"fingerprint": true, "artifact_current": true}}
	_, gaps, err = readers.ScanFindings(t.Context(), asked)
	testutil.FailErr(t, "findings of an unreadable file", err)
	if len(gaps) != 1 || gaps[0] != (recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: "old/package-lock.json", Count: 1}) {
		t.Errorf("gaps of an unreadable file = %+v", gaps)
	}

	lookupErr := errors.New("lookup unavailable")
	provider.ScannedDigest = func(_ context.Context, _, _, path string) (string, error) {
		if path == "old/package-lock.json" {
			return "", lookupErr
		}
		return textfile.StringSHA256(scanned[path]), nil
	}
	if rows, gaps, err := readers.FindingRequirements(t.Context(), recordrelations.Request{}); !errors.Is(err, lookupErr) || len(rows)+len(gaps) != 0 {
		t.Errorf("failed snapshot read returned %v, %v, %v", rows, gaps, err)
	}
	provider.ScannedDigest = func(context.Context, string, string, string) (string, error) { return "", nil }
	ask("scanned bytes that are no longer known", "SELECT count(*) FROM scan_findings WHERE artifact_current IS NULL", "3")
	write("package-lock.json", lock)
	store := provider.Passes.(*stubPassStore)
	provider.ScannedDigest = func(_ context.Context, revision, _, path string) (string, error) {
		if revision == scan.SourceSnapshotID {
			return textfile.StringSHA256(scanned[path]), nil
		}
		return "", nil
	}
	known, lost := scan, scan
	known.Findings = []api.SecurityFinding{scan.Findings[1], finding("absent", "package-lock.json", "npm", "absent", "1")}
	known.Findings = append(known.Findings, finding("versionless", "package-lock.json", "npm", "shared", ""))
	known.FindingsCount = len(known.Findings)
	lost.ID, lost.SourceSnapshotID = "scan-2", "snap-2"
	lost.Findings, lost.FindingsCount = []api.SecurityFinding{scan.Findings[1], finding("lost", "package-lock.json", "npm", "left", "1.0.0")}, 2
	for range 2 {
		scans := []api.CodeScan{known, lost}
		for range 2 {
			store.passScans["pass-1"] = scans
			ask("neither missing package nor missing snapshot hides another finding", "SELECT scan_id, fingerprint, requirement FROM finding_requirements", "scan-1|locked|left")
			_, gaps, err := readers.FindingRequirements(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "gaps in the requirements", err)
			counts := map[recordrelations.Incomplete]int{}
			for _, gap := range gaps {
				counts[gap]++
			}
			// A package the file does not hold is a complete answer.
			if want := map[recordrelations.Incomplete]int{
				{Reason: recordrelations.ReasonNotRetained, Subject: "package-lock.json", Count: 2}:       1,
				{Reason: recordrelations.ReasonUnrecordedHistory, Subject: "package-lock.json", Count: 1}: 1,
			}; !maps.Equal(counts, want) {
				t.Errorf("gaps = %v, want %v", counts, want)
			}
			slices.Reverse(scans)
		}
		slices.Reverse(known.Findings)
	}

	// A manifest states its requirements itself; a lock file that is not read does not.
	unread := scan
	unread.Findings = nil
	for _, path := range []string{"requirements.txt", "go.mod", "yarn.lock", "Gemfile.lock"} {
		scanned[path] = "shared 1.0.0\n"
		write(path, scanned[path])
		unread.Findings = append(unread.Findings, finding(path, path, "any", "shared", "1.0.0"))
	}
	unread.FindingsCount = len(unread.Findings)
	store.passScans["pass-1"] = []api.CodeScan{unread}
	rows, gaps, err := readers.FindingRequirements(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "requirements of unread layouts", err)
	var lacking []string
	for _, gap := range gaps {
		lacking = append(lacking, string(gap.Reason)+" "+gap.Subject)
	}
	slices.Sort(lacking)
	if len(rows) != 0 || !slices.Equal(lacking, []string{"unreadable Gemfile.lock", "unreadable yarn.lock"}) {
		t.Errorf("unread layouts gave %v and gaps %v", rows, lacking)
	}
}
