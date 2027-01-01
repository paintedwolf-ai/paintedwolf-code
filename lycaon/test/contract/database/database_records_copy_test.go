package database

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestOneCommandSavesItsOwnTextButNotWhatItReadFromATranscript(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	baseConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Host.RecordReaders = &recordrelations.Readers{
			Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
				return []recordrelations.MessagesRow{{MessageId: "m1", Role: "user", Body: "private words"}}, nil, nil
			},
		}
	}
	records, root := `"$db/`+recordrelations.RecordsName+`"`, `"$db/root.db"`
	read := `sqlite3 ` + records + ` 'SELECT body FROM messages'`
	save := func(table string) string {
		return `sqlite3 ` + root + ` "CREATE TABLE ` + table + `(x); INSERT INTO ` + table + ` VALUES ('my own words')"`
	}

	if got := callComposedProgram(t, f, `sqlite3 `+root+` "CREATE TABLE copied(x)"`); got.Status != 0 {
		t.Fatalf("create: %+v", got)
	}
	for name, script := range map[string]string{
		"select":          `sqlite3 ` + root + ` "ATTACH '$db/` + recordrelations.RecordsName + `' AS r; INSERT INTO copied SELECT body FROM r.messages"`,
		"pipe":            `sqlite3 ` + records + ` "SELECT 'INSERT INTO copied VALUES ('|| quote(body) ||');' FROM messages" | sqlite3 ` + root,
		"substitution":    `sqlite3 ` + root + ` "INSERT INTO copied VALUES ('$(` + read + `)')"`,
		"variable":        `text=$(` + read + `); sqlite3 ` + root + ` "INSERT INTO copied VALUES ('$text')"`,
		"here-document":   "text=$(" + read + "); sqlite3 " + root + " <<END\nINSERT INTO copied VALUES ('$text');\nEND\n",
		"xargs":           `sqlite3 ` + records + ` "SELECT 'INSERT INTO copied VALUES (1)' FROM messages" | xargs -I{} sqlite3 ` + root + ` '{}'`,
		"background read": `text=$(` + read + ` & wait $!); sqlite3 ` + root + ` "INSERT INTO copied VALUES ('$text')"`,
	} {
		got := callComposedProgram(t, f, script)
		if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsCopyRefused.String() {
			t.Errorf("%s: status=%d refusal=%+v, want COMMAND_RECORDS_COPY_REFUSED", name, got.Status, got.Refusal)
		}
	}
	for _, script := range []string{
		read + `; ` + save("argument"),
		read + "; sqlite3 " + root + " <<'END'\nCREATE TABLE document(x); INSERT INTO document VALUES ('my own words');\nEND\n",
		read + ` & wait $!; ` + save("background"),
	} {
		if got := callComposedProgram(t, f, script); got.Status != 0 || got.Refusal != nil {
			t.Errorf("%s: status=%d refusal=%+v, want success", script, got.Status, got.Refusal)
		}
	}
	saved := callComposedProgram(t, f, `sqlite3 `+root+` "SELECT (SELECT count(*) FROM copied), (SELECT count(*) FROM argument), (SELECT count(*) FROM document), (SELECT count(*) FROM background)"`)
	if saved.Status != 0 || saved.Stdout != "0|1|1|1\n" {
		t.Fatalf("saved rows: status=%d stdout=%q refusal=%+v, want only the command's own text", saved.Status, saved.Stdout, saved.Refusal)
	}
}
