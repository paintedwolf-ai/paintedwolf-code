package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// A row's text keeps the reference of a secret that the command states, in
// every form of giving SQL. Anywhere else in the SQL the secret stops it, and
// nothing is written.
func TestARowKeepsTheReferenceThatACommandStates(t *testing.T) {
	reference := secretmatch.ReferenceToken("0198f1aa-7c11-7000-8000-000000000001")
	db := `"$db/` + workspace.RecordsName + `"`
	insert := func(body string) string {
		return "INSERT INTO shared_findings(summary, body) VALUES ('s', " + body + ")"
	}
	for name, c := range map[string]struct {
		command, body string
	}{
		"argument":       {`K='` + reference + `'; sqlite3 ` + db + ` "` + insert("'use $K'") + `"`, "use " + reference},
		"open document":  {`K='` + reference + `'; sqlite3 ` + db + " <<EOF\n" + insert("'use $K'") + ";\nEOF", "use " + reference},
		"typed":          {`sqlite3 ` + db + " <<'EOF'\n" + insert("'use "+reference+"'") + ";\nEOF", "use " + reference},
		"pipe":           {`K='` + reference + `'; echo "` + insert("'a' || '$K'") + `" | sqlite3 ` + db, "a" + reference},
		"in a comment":   {`K='` + reference + `'; sqlite3 ` + db + " <<EOF\n-- $K\n" + insert("'plain'") + ";\nEOF", "plain"},
		"read in a file": {`sqlite3 ` + db + ` < found.sql`, "found " + reference},
		"read and given": {`sqlite3 ` + db + ` "$(cat found.sql)"`, "found " + reference},
		"measured":       {command: `K='` + reference + `'; sqlite3 ` + db + ` "` + insert("length('$K')") + `"`},
		"compared":       {command: `K='` + reference + `'; sqlite3 ` + db + ` "SELECT body = '$K' FROM shared_findings"`},
		"parameter":      {command: `K='` + reference + `'; sqlite3 ` + db + " <<EOF\n.parameter set :k \"'$K'\"\n" + insert(":k") + ";\nEOF"},
		"temporary":      {command: `K='` + reference + `'; sqlite3 ` + db + ` "CREATE TEMP TABLE x(a); INSERT INTO x VALUES ('$K')"`},
		"encoded":        {command: `K='` + reference + `'; B=$(printf %s "$K" | base64); sqlite3 ` + db + ` "` + insert("'$B'") + `"`},
	} {
		t.Run(name, func(t *testing.T) {
			f, bench := recordWriteFixture(t)
			testutil.FailErr(t, "write found text", os.WriteFile(filepath.Join(f.Dir, "found.sql"), []byte(insert("'found "+reference+"'")+";\n"), 0o600))
			out, err := f.Call(t, t.Context(), c.command)
			var bodies []string
			rows, readErr := bench.DB().QueryContext(t.Context(), "SELECT body FROM bench_findings")
			testutil.FailErr(t, "read findings", readErr)
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var body string
				testutil.FailErr(t, "read finding", rows.Scan(&body))
				bodies = append(bodies, body)
			}
			testutil.FailErr(t, "read findings", rows.Err())
			if c.body != "" {
				testutil.FailErr(t, "write a row", err)
				if strings.Join(bodies, "\n") != c.body {
					t.Fatalf("the row holds %q: %s", bodies, out)
				}
				return
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.SecretValueOpaque || len(bodies) != 0 {
				t.Fatalf("rows %q, error %v: %s", bodies, err, out)
			}
			if tables, _ := reject.Data["secret_row_tables"].([]string); strings.Join(tables, " ") != "host_resources shared_findings" {
				t.Errorf("the refusal names %v", reject.Data)
			}
		})
	}
}
