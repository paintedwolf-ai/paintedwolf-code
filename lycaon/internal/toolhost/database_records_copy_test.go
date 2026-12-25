package toolhost

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestOneCommandCannotSaveWhatItReadFromATranscript(t *testing.T) {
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
	records, root := `"$db/`+workspace.RecordsName+`"`, `"$db/root.db"`
	read := `sqlite3 ` + records + ` 'SELECT body FROM messages'`
	save := func(table string) string {
		return `sqlite3 ` + root + ` "CREATE TABLE ` + table + `(x); INSERT INTO ` + table + ` VALUES ('private words')"`
	}

	got := callComposedProgram(t, f, read+`; `+save("copied"))
	if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsCopyRefused.String() {
		t.Fatalf("save after a transcript read in one command: status=%d refusal=%+v, want COMMAND_RECORDS_COPY_REFUSED", got.Status, got.Refusal)
	}
	got = callComposedProgram(t, f, `sqlite3 `+records+` "SELECT 'CREATE TABLE piped AS SELECT ''' || body || ''';' FROM messages" | sqlite3 `+root)
	if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsCopyRefused.String() {
		t.Fatalf("save of a piped transcript read: status=%d refusal=%+v, want COMMAND_RECORDS_COPY_REFUSED", got.Status, got.Refusal)
	}
	got = callComposedProgram(t, f, `sqlite3 `+root+` "CREATE TABLE late(x)"; `+read+` & wait $!; sqlite3 `+root+` "INSERT INTO late VALUES ('private words')"`)
	if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsCopyRefused.String() {
		t.Fatalf("save after a background transcript read: status=%d refusal=%+v, want COMMAND_RECORDS_COPY_REFUSED", got.Status, got.Refusal)
	}
	for _, script := range []string{read, save("kept")} {
		if got := callComposedProgram(t, f, script); got.Status != 0 || got.Refusal != nil {
			t.Fatalf("%s: status=%d refusal=%+v, want success", script, got.Status, got.Refusal)
		}
	}
	list := callComposedProgram(t, f, `sqlite3 `+root+` "SELECT name FROM main.sqlite_schema WHERE name IN ('copied','piped','kept')"`)
	if list.Status != 0 || list.Stdout != "kept\n" {
		t.Fatalf("saved tables: status=%d stdout=%q refusal=%+v, want only kept", list.Status, list.Stdout, list.Refusal)
	}
	late := callComposedProgram(t, f, `sqlite3 `+root+` "SELECT count(*) FROM late"`)
	if late.Status != 0 || late.Stdout != "0\n" {
		t.Fatalf("rows saved after a background read: status=%d stdout=%q refusal=%+v, want none", late.Status, late.Stdout, late.Refusal)
	}
}
