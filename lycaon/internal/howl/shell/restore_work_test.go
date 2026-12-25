//go:build !race

package shell

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every change the host lets a program save can be taken back, whatever work
// that takes. The drops of one transaction have a limit each, and the restore
// of them all needs more than one such limit.
func TestRestoreTakesBackEveryAllowedChange(t *testing.T) {
	const rows, tables = 400_000, 6
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, fmt.Sprintf("CREATE TABLE t0(n); WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<%d) INSERT INTO t0 SELECT 0 FROM c", rows))
	drops, counts := "BEGIN; DROP TABLE t0;", "SELECT (SELECT count(*) FROM t0)"
	for i := 1; i < tables; i++ {
		invoke(t, h, fmt.Sprint("copy", i), 0, "", mainPath, fmt.Sprintf("CREATE TABLE t%d AS SELECT n FROM t0", i))
		drops += fmt.Sprintf(" DROP TABLE t%d;", i)
		counts += fmt.Sprintf("+(SELECT count(*) FROM t%d)", i)
	}
	r := invoke(t, h, "drop", 0, "", mainPath, drops+" COMMIT")
	_, err := Restore(t.Context(), transferOwner(h, "restore", mainPath), r.Commits[len(r.Commits)-1].Generation)
	testutil.FailErr(t, "restore", err)
	invoke(t, h, "count", 0, fmt.Sprintln(rows*tables), mainPath, counts)
}
