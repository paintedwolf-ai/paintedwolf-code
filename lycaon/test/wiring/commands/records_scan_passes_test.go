package commands

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// startScanPass requests a scan of the whole project as its scan button does.
func startScanPass(t *testing.T, h *wiring.Harness, projectID string) string {
	t.Helper()
	out := doJSON[wire.FullScanResponse](t, h, http.MethodPost, "/v1/projects/"+projectID+"/scans", wire.FullScanRequest{}, http.StatusAccepted)
	if len(out.Passes) != 1 {
		t.Fatalf("requested one pass, got %+v", out.Passes)
	}
	return out.Passes[0].AssessmentID
}

// A pass requested for a project covers every root it had. Until each root has
// its result the pass is not complete from any of them, and a later attempt
// that fails in one root leaves the last complete pass current.
func TestApplicationScanPassCoversEveryRoot(t *testing.T) {
	r := newRecordsRoots(t)
	sess, err := r.run.h.Store.Sessions.Get(t.Context(), r.run.session)
	testutil.FailErr(t, "load session", err)
	project, err := r.run.h.Server.Admin.Scan.Projects.Get(t.Context(), sess.ProjectID)
	testutil.FailErr(t, "load project", err)
	alphaDir, err := scan.CanonicalPath(r.run.dir)
	testutil.FailErr(t, "canonical folder", err)
	var rootIDs []string
	rootAt := map[string]string{}
	var betaDir string
	for _, root := range project.Roots {
		dir, err := scan.CanonicalPath(root.Path)
		testutil.FailErr(t, "canonical root folder", err)
		rootIDs = append(rootIDs, root.ID)
		rootAt[dir] = root.ID
		if dir != alphaDir {
			betaDir = dir
		}
	}
	if len(rootIDs) != 2 || betaDir == "" {
		t.Fatalf("project roots = %v (alpha=%q beta=%q), want alpha and beta", rootIDs, alphaDir, betaDir)
	}

	// Every query runs in both roots and once for the session.
	var sql []string
	for _, db := range []string{"main", "db1"} {
		sql = append(sql,
			"SELECT '"+db+" pass', pass_id || '|' || state || '|' || complete FROM "+db+".scan_passes ORDER BY started_at",
			"SELECT '"+db+" roots', required_roots FROM "+db+".scan_passes",
			"SELECT '"+db+" current', pass_id FROM "+db+".scan_current_assessment",
			"SELECT '"+db+" latest', pass_id || '|' || complete FROM "+db+".scan_latest_attempt",
			"SELECT '"+db+" found', rule_id FROM "+db+".scan_findings ORDER BY rule_id")
	}
	sql = append(sql, "SELECT DISTINCT 'session', pass_id || '|' || state || '|' || complete || '|' || current_assessment || '|' || latest_attempt FROM db2.scan_status",
		"SELECT 'gap', relation || '|' || reason || '|' || subject FROM db2.coverage")
	attach := []string{"beta.db", "records.db"}

	type standing struct {
		// gaps names each relation whose answer lacks something, why, and for
		// which root or pass.
		gaps, passes, current, latest, session []string
	}
	read := func(when string, want standing) []map[string][]string {
		t.Helper()
		out := recordsTurn(t, r.run, recordsShellStep("alpha", attach, sql), recordsPythonStep("alpha", attach, sql))
		var all []map[string][]string
		for i, tool := range []string{"command", "python"} {
			stdout := completedProbeStdout
			if len(want.gaps) > 0 {
				stdout = partialStdout
			}
			got := recordsRows(stdout(t, out[i], tool))
			all = append(all, got)
			joinsWant(t, when+": "+tool+" gaps", sorted(got["gap"]), sorted(want.gaps)...)
			joinsWant(t, when+": "+tool+" session", sorted(got["session"]), sorted(want.session)...)
			for _, db := range []string{"main", "db1"} {
				what := when + ": " + tool + " " + db
				joinsWant(t, what+" passes", sorted(got[db+" pass"]), sorted(want.passes)...)
				joinsWant(t, what+" current", got[db+" current"], want.current...)
				joinsWant(t, what+" latest", got[db+" latest"], want.latest...)
				if len(got[db+" roots"]) != len(want.passes) {
					t.Errorf("%s required_roots rows = %d, want %d", what, len(got[db+" roots"]), len(want.passes))
				}
				for _, raw := range got[db+" roots"] {
					var required []struct {
						RootID      string `json:"root_id"`
						Incarnation string `json:"incarnation"`
					}
					testutil.FailErr(t, "decode required roots", json.Unmarshal([]byte(raw), &required))
					var ids []string
					for _, root := range required {
						ids = append(ids, root.RootID)
						if root.Incarnation == "" {
							t.Errorf("%s: required root %s names no incarnation", what, root.RootID)
						}
					}
					joinsWant(t, what+" required roots", sorted(ids), sorted(rootIDs)...)
				}
			}
		}
		return all
	}

	first := startScanPass(t, r.run.h, sess.ProjectID)
	read("requested", standing{
		gaps:   []string{"scan_findings|settling|" + rootIDs[0], "scan_findings|settling|" + rootIDs[1], "scan_status|settling|" + first},
		passes: []string{first + "|running|0"}, latest: []string{first + "|0"}, session: []string{first + "|running|0|0|1"},
	})
	scanned := []string{r.run.h.SettleNextScan(t, first, wiring.FoundIn).CanonicalPath}
	awaited := slices.DeleteFunc(slices.Clone(rootIDs), func(id string) bool { return id == rootAt[scanned[0]] })
	read("one root settled", standing{
		gaps:   []string{"scan_findings|settling|" + awaited[0], "scan_status|settling|" + first},
		passes: []string{first + "|running|0"}, latest: []string{first + "|0"}, session: []string{first + "|running|0|0|1"},
	})
	scanned = append(scanned, r.run.h.SettleNextScan(t, first, wiring.FoundIn).CanonicalPath)
	if !slices.Equal(sorted(scanned), sorted([]string{alphaDir, betaDir})) {
		t.Fatalf("settled scan roots = %v, want [%s %s]", scanned, alphaDir, betaDir)
	}
	for _, got := range read("both roots settled", standing{
		passes: []string{first + "|settled|1"}, current: []string{first}, latest: []string{first + "|1"}, session: []string{first + "|settled|1|1|1"},
	}) {
		alpha, beta := got["main found"], got["db1 found"]
		joinsWant(t, "alpha's finding", alpha, "in "+alphaDir)
		joinsWant(t, "beta's finding", beta, "in "+betaDir)
	}

	// An unchanged folder has nothing new to scan.
	for _, root := range project.Roots {
		joinsWrite(t, root.Path, map[string]string{"tracked.txt": "changed\n"})
	}
	second := startScanPass(t, r.run.h, sess.ProjectID)
	failed := r.run.h.SettleNextScan(t, second, nil).CanonicalPath
	r.run.h.SettleNextScan(t, second, wiring.FoundIn)
	read("a later attempt failed in one root", standing{
		gaps:    []string{"scan_findings|not_completed|" + rootAt[failed]},
		passes:  []string{first + "|settled|1", second + "|settled|0"},
		current: []string{first}, latest: []string{second + "|0"},
		session: []string{first + "|settled|1|1|0", second + "|settled|0|0|1"},
	})
}
